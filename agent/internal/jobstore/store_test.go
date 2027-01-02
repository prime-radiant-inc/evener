package jobstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/fuzz/fault"
)

func TestStoreAppendThenLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	s := openStore(t, path)
	start := time.Unix(1, 0).UTC()
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A", Type: JobShell, OwnerSessionID: "S1", VisibleToSession: "S1", StartedAt: &start})
	appendEvent(t, s, Event{Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted, TerminalGen: "GEN1"})
	recs, err := s.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if recs["job_A"].Status != StatusCompleted {
		t.Errorf("status = %q, want completed", recs["job_A"].Status)
	}
}

func TestStoreLoadWatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{
		Kind:    EventWatchRegistered,
		WatchID: "watch_A",
		Watch: &WatchEvent{
			Generation:       "wg_1",
			OwnerSessionID:   "owner",
			VisibleSessionID: "owner",
			Target:           "job_A",
			SendTo:           "dlg_obs",
			ConfigHash:       "hash_A",
		},
	})
	appendEvent(t, s, Event{
		Kind:    EventWatchCleared,
		WatchID: "watch_A",
		Watch:   &WatchEvent{Generation: "wg_1", EndReason: "cleared"},
	})

	watches, err := s.LoadWatches()
	if err != nil {
		t.Fatalf("load watches: %v", err)
	}
	w := watches["watch_A"]
	if w == nil {
		t.Fatal("watch watch_A missing")
	}
	if w.Active || w.EndReason != "cleared" || w.Target != "job_A" || w.SendTo != "dlg_obs" {
		t.Fatalf("watch = %+v, want cleared watch_A", w)
	}
}

func TestStoreAppendBatchAssignsContiguousSeq(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A"})

	if err := s.AppendBatch([]Event{
		{Kind: EventWatchRegistered, WatchID: "watch_A", Watch: &WatchEvent{Generation: "wg_1"}},
		{Kind: EventWatchCleared, WatchID: "watch_A", Watch: &WatchEvent{Generation: "wg_1", EndReason: "cleared"}},
	}); err != nil {
		t.Fatalf("AppendBatch: %v", err)
	}

	raw := readAllEvents(t, s)
	if len(raw) != 3 {
		t.Fatalf("events = %+v, want 3", raw)
	}
	if raw[1].Seq != 2 || raw[2].Seq != 3 {
		t.Fatalf("batch seqs = %d,%d, want 2,3", raw[1].Seq, raw[2].Seq)
	}
}

func TestStoreAppendBatchRollsBackWholeBatchOnMarshalFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A"})

	err := s.AppendBatch([]Event{
		{Kind: EventWatchRegistered, WatchID: "watch_A", Watch: &WatchEvent{Generation: "wg_1"}},
		{Kind: EventJobFinished, JobID: "job_bad", StructuredResult: make(chan int)},
	})
	if err == nil {
		t.Fatal("AppendBatch succeeded, want marshal failure")
	}
	if s.seq != 1 {
		t.Fatalf("seq after failed batch = %d, want 1", s.seq)
	}
	raw := readAllEvents(t, s)
	if len(raw) != 1 || raw[0].Seq != 1 || raw[0].JobID != "job_A" {
		t.Fatalf("failed batch changed store: %+v", raw)
	}
}

func TestStoreAssignsMonotonicSeq(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A"})
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_B"})
	raw := readAllEvents(t, s)
	if len(raw) != 2 || raw[0].Seq != 1 || raw[1].Seq != 2 {
		t.Errorf("seqs not monotonic from 1: %+v", raw)
	}
}

func TestStoreRecoversSeqAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s1 := openStore(t, path)
	appendEvent(t, s1, Event{Kind: EventJobStarted, JobID: "job_A"})
	closeStore(t, s1)

	s2, err := Open(path) // reopen: must continue seq at 2, not restart at 1
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	appendEvent(t, s2, Event{Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted})
	raw := readAllEvents(t, s2)
	if raw[len(raw)-1].Seq != 2 {
		t.Errorf("seq after reopen = %d, want 2", raw[len(raw)-1].Seq)
	}
}

func TestStoreOpenTerminatesValidTrailingEventBeforeAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	first, err := json.Marshal(Event{Kind: EventJobStarted, Seq: 1, JobID: "job_A"})
	if err != nil {
		t.Fatalf("marshal first event: %v", err)
	}
	if err := os.WriteFile(path, first, 0o644); err != nil {
		t.Fatalf("write unterminated store: %v", err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_B"})
	raw := readAllEvents(t, s)
	if len(raw) != 2 {
		t.Fatalf("events after recovery and append = %+v, want two events", raw)
	}
	if raw[0].JobID != "job_A" || raw[1].JobID != "job_B" {
		t.Fatalf("events after recovery and append = %+v, want job_A then job_B", raw)
	}

	recovered, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read recovered store: %v", err)
	}
	if !bytes.Contains(recovered, []byte("}\n{")) || recovered[len(recovered)-1] != '\n' {
		t.Fatalf("recovered store = %q, want JSONL-delimited events", recovered)
	}
}

func TestStoreDoesNotAdvanceSeqAfterFailedAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A"})
	if err := s.f.Close(); err != nil {
		t.Fatalf("close underlying file: %v", err)
	}

	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_B"}); err == nil {
		t.Fatal("append after underlying file close succeeded, want error")
	}
	if s.seq != 1 {
		t.Fatalf("seq after failed append = %d, want 1", s.seq)
	}

	reopened := openStore(t, path)
	appendEvent(t, reopened, Event{Kind: EventJobStarted, JobID: "job_C"})
	raw := readAllEvents(t, reopened)
	if raw[len(raw)-1].Seq != 2 {
		t.Errorf("seq after failed append and reopen = %d, want 2", raw[len(raw)-1].Seq)
	}
}

func TestStoreRollbackTruncatesTouchedAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A"})

	s.mu.Lock()
	startOffset, err := s.f.Seek(0, io.SeekEnd)
	if err != nil {
		s.mu.Unlock()
		t.Fatalf("seek eof: %v", err)
	}
	if _, err := s.f.WriteString("{partial"); err != nil {
		s.mu.Unlock()
		t.Fatalf("write partial append: %v", err)
	}
	writeErr := errors.New("write failed")
	err = s.appendFailureLocked("write event", writeErr, startOffset, []byte("{partial"))
	s.mu.Unlock()
	if !errors.Is(err, writeErr) {
		t.Fatalf("rollback error = %v, want wrapped write error", err)
	}

	raw := readAllEvents(t, s)
	if len(raw) != 1 || raw[0].Seq != 1 {
		t.Fatalf("rollback left unexpected events: %+v", raw)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() != startOffset {
		t.Fatalf("size after rollback = %d, want %d", info.Size(), startOffset)
	}
}

func TestStoreRejectsOperationsAfterClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A"})
	closeStore(t, s)

	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_B"}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("append after close error = %v, want %v", err, ErrStoreClosed)
	}
	if _, err := s.Load(); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("load after close error = %v, want %v", err, ErrStoreClosed)
	}
	if _, err := s.LoadEvents(); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("LoadEvents after close error = %v, want %v", err, ErrStoreClosed)
	}
	if err := s.Close(); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("second close error = %v, want %v", err, ErrStoreClosed)
	}

	reopened := openStore(t, path)
	raw := readAllEvents(t, reopened)
	if len(raw) != 1 || raw[0].Seq != 1 {
		t.Fatalf("closed append changed file: %+v", raw)
	}
}

func TestStoreParseErrorIncludesLineNumber(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	data := []byte("{\"kind\":\"job_started\",\"seq\":1,\"job_id\":\"job_A\"}\n{bad json}\n")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write corrupt store: %v", err)
	}

	_, err := Open(path)
	if err == nil {
		t.Fatal("open corrupt store succeeded, want error")
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("parse error = %q, want line number", err)
	}
}

func TestStoreOpenTruncatesTrailingPartialLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	data := []byte("{\"kind\":\"job_started\",\"seq\":1,\"job_id\":\"job_A\"}\n{\"kind\":\"job_finished\"")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write store: %v", err)
	}

	s := openStore(t, path)
	raw := readAllEvents(t, s)
	if len(raw) != 1 || raw[0].JobID != "job_A" {
		t.Fatalf("events after recovery = %+v, want first event only", raw)
	}
	recovered, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read recovered store: %v", err)
	}
	if string(recovered) != "{\"kind\":\"job_started\",\"seq\":1,\"job_id\":\"job_A\"}\n" {
		t.Fatalf("recovered store = %q, want partial line truncated", recovered)
	}

	// Opening repaired the file, so the size the store will append to must be
	// the repaired size it re-sampled, not the torn one it first saw.
	s.mu.Lock()
	size := s.journalSize
	s.mu.Unlock()
	if size != int64(len(recovered)) {
		t.Fatalf("journalSize = %d after open, want the repaired size %d", size, len(recovered))
	}

	// The repaired journal must accept an append on its own line: a leftover
	// fragment would make the next record join it rather than decode.
	appendEvent(t, s, Event{Kind: EventJobFinished, JobID: "job_A"})
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal after append: %v", err)
	}
	if lines := strings.Count(string(after), "\n"); lines != 2 {
		t.Fatalf("journal holds %d lines after append, want one line per event", lines)
	}
	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents after append: %v", err)
	}
	if len(events) != 2 || events[0].Seq != 1 || events[1].Seq != 2 {
		t.Fatalf("events after append = %+v, want seqs 1,2", events)
	}
}

func TestStoreOpenTruncatesWholeFileTrailingPartialLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	data := []byte("{\"kind\":\"job_started\",\"seq\":1")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write store: %v", err)
	}

	s := openStore(t, path)
	raw := readAllEvents(t, s)
	if len(raw) != 0 {
		t.Fatalf("events after recovery = %+v, want none", raw)
	}
	recovered, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read recovered store: %v", err)
	}
	if len(recovered) != 0 {
		t.Fatalf("recovered store = %q, want empty file", recovered)
	}
}

func TestStoreOpenTruncatesTrailingPartialJSONCuts(t *testing.T) {
	prefix := "{\"kind\":\"job_started\",\"seq\":1,\"job_id\":\"job_A\"}\n"
	for _, tc := range []struct {
		name    string
		partial string
	}{
		{
			name:    "boolean",
			partial: "{\"kind\":\"job_session_assigned\",\"seq\":2,\"job_id\":\"job_A\",\"resumable\":tru",
		},
		{
			name:    "number",
			partial: "{\"kind\":\"job_finished\",\"seq\":2,\"job_id\":\"job_A\",\"output_bytes\":12e",
		},
		{
			name:    "string",
			partial: "{\"kind\":\"job_started\",\"seq\":2,\"job_id\":\"job_",
		},
		{
			name:    "key",
			partial: "{\"seq\":2,\"kind\":",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			data := []byte(prefix + tc.partial)
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatalf("write store: %v", err)
			}

			s := openStore(t, path)
			raw := readAllEvents(t, s)
			if len(raw) != 1 || raw[0].JobID != "job_A" {
				t.Fatalf("events after recovery = %+v, want first event only", raw)
			}
			recovered, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read recovered store: %v", err)
			}
			if string(recovered) != prefix {
				t.Fatalf("recovered store = %q, want partial line truncated", recovered)
			}
		})
	}
}

func TestStoreOpenPreservesCorruptTrailingLineError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	data := []byte("{\"kind\":\"job_started\",\"seq\":1,\"job_id\":\"job_A\"}\n{\"kind\":}")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write store: %v", err)
	}

	_, err := Open(path)
	if err == nil {
		t.Fatal("open corrupt trailing store succeeded, want error")
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("parse error = %q, want line number", err)
	}
	recovered, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read recovered store: %v", readErr)
	}
	if !bytes.Equal(recovered, data) {
		t.Fatalf("recovered store = %q, want corrupt trailing line preserved", recovered)
	}
}

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

func appendEvent(t *testing.T, s *Store, e Event) {
	t.Helper()
	if err := s.Append(e); err != nil {
		t.Fatalf("append %s/%s: %v", e.Kind, e.JobID, err)
	}
}

func readAllEvents(t *testing.T, s *Store) []Event {
	t.Helper()
	raw, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	return raw
}

func closeStore(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestStoreHasJobEventSeesAppendsAndLeavesJournalIntact(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "jobs.jsonl"))
	if held, err := s.HasJobEvent(EventJobFinished, "job_A", "GEN1"); err != nil || held {
		t.Fatalf("empty journal HasJobEvent = %v, %v; want false, nil", held, err)
	}
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A", Type: JobShell})
	if held, err := s.HasJobEvent(EventJobFinished, "job_A", "GEN1"); err != nil || held {
		t.Fatalf("started-only HasJobEvent = %v, %v; want false, nil", held, err)
	}
	appendEvent(t, s, Event{Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted, TerminalGen: "GEN1"})
	if held, err := s.HasJobEvent(EventJobFinished, "job_A", "GEN1"); err != nil || !held {
		t.Fatalf("finished HasJobEvent = %v, %v; want true, nil", held, err)
	}

	events, err := s.LoadEvents()
	if err != nil || len(events) != 2 {
		t.Fatalf("LoadEvents after HasJobEvent = %d events, %v; want 2, nil", len(events), err)
	}
}

// A record keeps only its first finish and the notifications that match it, so the
// store has to remember the events that left no trace on the record.
func TestStoreHasJobEventRemembersEventsTheRecordIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A", Type: JobShell})
	appendEvent(t, s, Event{Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted, TerminalGen: "GEN1"})
	appendEvent(t, s, Event{Kind: EventJobFinished, JobID: "job_A", Status: StatusFailed, TerminalGen: "GEN2"})
	appendEvent(t, s, Event{Kind: EventJobNotificationPending, JobID: "job_A", TerminalGen: "GEN2"})
	check := func(s *Store, when string) {
		t.Helper()
		for _, c := range []struct {
			kind  EventKind
			jobID string
			gen   string
			want  bool
		}{
			{EventJobStarted, "job_A", "", true},
			{EventJobStarted, "job_B", "", false},
			{EventJobFinished, "job_A", "GEN1", true},
			{EventJobFinished, "job_A", "GEN2", true},
			{EventJobFinished, "job_A", "GEN3", false},
			{EventJobNotificationPending, "job_A", "GEN1", false},
			{EventJobNotificationPending, "job_A", "GEN2", true},
		} {
			got, err := s.HasJobEvent(c.kind, c.jobID, c.gen)
			if err != nil || got != c.want {
				t.Errorf("%s: HasJobEvent(%s, %s, %q) = %v, %v; want %v, nil", when, c.kind, c.jobID, c.gen, got, err, c.want)
			}
		}
	}
	check(s, "after appends")
	closeStore(t, s)
	check(openStore(t, path), "after reopening")
}

// A fold built one event at a time must agree with a fold of the whole journal,
// and events a foreign writer left out of sequence must not break that.
func TestStoreFoldsMatchAFullFoldWhenSequenceGoesBackwards(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	rewriteLog(t, path, []Event{
		{Seq: 5, Kind: EventJobFinished, JobID: "job_A", Status: StatusFailed, TerminalGen: "LATE"},
		{Seq: 1, Kind: EventJobStarted, JobID: "job_A", Type: JobShell, Command: "true"},
		{Seq: 3, Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted, TerminalGen: "FIRST"},
	})
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobNotificationPending, JobID: "job_A", TerminalGen: "FIRST"})
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_B", Type: JobShell})
	got, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	want := Fold(readAllEvents(t, s))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("incremental folds = %+v, want %+v", got, want)
	}
	if a := got["job_A"]; a.TerminalGen != "FIRST" || a.NotifyState != NotifyPending {
		t.Fatalf("job_A = %+v, want the earlier-sequenced finish to win and its notification pending", a)
	}
}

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

func TestFirstJobRecordOutlivesAPowerCut(t *testing.T) {
	const dir = "/state/sessions/one"
	fs, err := fault.NewPowerLossFs(dir)
	if err != nil {
		t.Fatal(err)
	}
	const path = dir + "/jobs.jsonl"
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"}); err != nil {
		t.Fatal(err)
	}
	restored, err := openFs(fs.AfterPowerLoss()["names lost"], path)
	if err != nil {
		t.Fatal(err)
	}
	if restored.seq != s.seq {
		t.Fatalf("records after the cut = %d, want %d", restored.seq, s.seq)
	}
}

const largeJournalCommand = 25 << 20

// appendUnterminatedLine appends prefix, width filler letters and suffix to the
// journal at path, with no newline. It writes the filler in blocks, so a wide
// line costs the test no copy of itself.
func appendUnterminatedLine(t *testing.T, path, prefix string, width int, suffix string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	write := func(s string) {
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	write(prefix)
	block := strings.Repeat("c", 1<<20)
	for remaining := width; remaining > 0; remaining -= len(block) {
		write(block[:min(remaining, len(block))])
	}
	write(suffix)
}

// TestStoreReadsBackEveryEventItAppends pins the writer/reader contract: the
// store never refuses an event, so every reader must accept any line the store
// itself wrote intact. The event is wider than 8 MiB and spans many pages of the
// paged reader; TestScanEvents_DefaultAdmitsAWideUnterminatedTail and
// TestReadPagePlacesNoDefaultLimitOnALine cover those readers' default limits.
func TestStoreReadsBackEveryEventItAppends(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	command := strings.Repeat("c", 9<<20)
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_wide", Command: command}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_after"}); err != nil {
		t.Fatalf("Append after the wide event: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("reopen over a wide event: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	events, err := reopened.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	if len(events) != 2 || events[0].Command != command || events[1].JobID != "job_after" {
		t.Fatalf("LoadEvents returned %d events, want the wide event intact and the one after it", len(events))
	}
	if _, err := reopened.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}

	scanned, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	if len(scanned) != 2 {
		t.Fatalf("ScanEvents returned %d events, want 2", len(scanned))
	}

	var cursor PageCursor
	var paged []Event
	for {
		page, complete, err := ReadPage(context.Background(), path, &cursor, 1<<20, 1)
		if err != nil {
			t.Fatalf("ReadPage: %v", err)
		}
		paged = append(paged, page...)
		if complete {
			break
		}
	}
	if len(paged) != 2 || paged[0].Command != command {
		t.Fatalf("ReadPage returned %d events, want the wide event intact and the one after it", len(paged))
	}
}

// TestReadPagePlacesNoDefaultLimitOnALine pins that the paged reader does not
// give up on a line because of its width: a page that carries a line past
// largeJournalCommand bytes advances like any other. The line is a hole in a
// sparse file with no newline, so it costs no write and no JSON decode.
func TestReadPagePlacesNoDefaultLimitOnALine(t *testing.T) {
	t.Parallel()
	const page = 4 << 10
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, largeJournalCommand+2*page); err != nil {
		t.Fatal(err)
	}
	// Stand the cursor where paging the hole up to that width leaves it, holding
	// the zero bytes read so far, so one page crosses the width.
	var cursor PageCursor
	cursor.Journal.Offset = largeJournalCommand
	cursor.Journal.Pending = make([]byte, largeJournalCommand, largeJournalCommand+page)
	if _, complete, err := ReadPage(context.Background(), path, &cursor, page, 1); err != nil || complete {
		t.Fatalf("ReadPage past %d bytes of one line = complete %v, error %v, want an incomplete page", largeJournalCommand, complete, err)
	}
	if got := len(cursor.Journal.Pending); got != largeJournalCommand+page {
		t.Fatalf("cursor carries %d bytes of the line, want %d", got, largeJournalCommand+page)
	}
}

// TestStoreRepairsATornTailOnlyInTheFileItAppendsThrough pins that tail repair
// reads its evidence from, and cuts, one file: the one the store's handle holds.
// When the journal's name reaches a different file, that file's torn tail says
// nothing about the store's own bytes, and the store's records must survive.
func TestStoreRepairsATornTailOnlyInTheFileItAppendsThrough(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	aside := filepath.Join(dir, "aside.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	for i := range 2 {
		if err := s.Append(incrementalTestEvent(i)); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"kind":`), 0o644); err != nil {
		t.Fatal(err)
	}

	_, _ = s.LoadEvents()

	after, err := os.Stat(aside)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("the store's own journal holds %d bytes after a load, want its %d: a repair cut it on another file's evidence", after.Size(), before.Size())
	}
}

// TestStoreRepairsAWideTornRecord pins that the tail repair accepts any record
// the store can write: a crash part-way through a wide event leaves a torn
// record wider than any fixed line budget, and it must still be cut so the
// next append starts on a clean line.
func TestStoreRepairsAWideTornRecord(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	committed, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	appendUnterminatedLine(t, path, `{"kind":"job_started","seq":2,"job_id":"job_torn","command":"`, largeJournalCommand, "")

	if _, err := s.CommittedJournal(context.Background()); err != nil {
		t.Fatalf("CommittedJournal over a wide torn record: %v", err)
	}
	repaired, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Size() != committed.Size() {
		t.Fatalf("journal holds %d bytes after repair, want the committed %d", repaired.Size(), committed.Size())
	}
	if err := s.Append(incrementalTestEvent(1)); err != nil {
		t.Fatalf("Append after repair: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents after repair: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("LoadEvents returned %d events, want the committed event and the one appended after repair", len(events))
	}
}

func noteEvent(jobID string) Event {
	return Event{Kind: EventJobStarted, JobID: jobID, Type: JobShell}
}

func requireRisingNumbers(t *testing.T, path string, want ...string) {
	t.Helper()
	events, err := ReadEvents(path)
	if err != nil {
		t.Fatalf("read the journal: %v", err)
	}
	if len(events) != len(want) {
		t.Fatalf("journal holds %d records, want %d: %+v", len(events), len(want), events)
	}
	for i, event := range events {
		if event.Seq != int64(i+1) || event.JobID != want[i] {
			t.Fatalf("record %d is %s with number %d, want %s with %d", i, event.JobID, event.Seq, want[i], i+1)
		}
	}
}

func appendNote(t *testing.T, store *Store, jobID string) {
	t.Helper()
	if err := store.Append(noteEvent(jobID)); err != nil {
		t.Fatalf("append %s: %v", jobID, err)
	}
}

func TestWithStoreWritesThroughTheOpenStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	open, err := Open(path)
	if err != nil {
		t.Fatalf("open the journal: %v", err)
	}
	appendNote(t, open, "first")
	if err := WithStore(path, func(store *Store) error { return store.Append(noteEvent("second")) }); err != nil {
		t.Fatalf("append beside the open store: %v", err)
	}
	appendNote(t, open, "third")
	if err := open.Close(); err != nil {
		t.Fatalf("close the journal: %v", err)
	}
	// Nothing holds the journal now, and the caller still gets it.
	if err := WithStore(path, func(store *Store) error { return store.Append(noteEvent("fourth")) }); err != nil {
		t.Fatalf("append to the closed journal: %v", err)
	}
	requireRisingNumbers(t, path, "first", "second", "third", "fourth")
}

func TestAStoreOpensAfterTheJournalsUserIsDone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	opened := make(chan error, 1)
	err := WithStore(path, func(store *Store) error {
		appendNote(t, store, "first")
		go func() {
			next, err := Open(path)
			if err == nil {
				if err = next.Append(noteEvent("third")); err == nil {
					err = next.Close()
				}
			}
			opened <- err
		}()
		appendNote(t, store, "second")
		return nil
	})
	if err != nil {
		t.Fatalf("use the journal: %v", err)
	}
	if err := <-opened; err != nil {
		t.Fatalf("open the journal afterwards: %v", err)
	}
	requireRisingNumbers(t, path, "first", "second", "third")
}

// A store that lost track of the journal's bytes writes nothing more, and
// nobody has to wait for its owner to close it.
func TestWithStorePassesOverAStoreThatCannotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	broken, err := Open(path)
	if err != nil {
		t.Fatalf("open the journal: %v", err)
	}
	t.Cleanup(func() { _ = broken.Close() })
	appendNote(t, broken, "first")
	broken.mu.Lock()
	broken.refused = new(refusedAppend)
	broken.mu.Unlock()
	if err := WithStore(path, func(store *Store) error { return store.Append(noteEvent("second")) }); err != nil {
		t.Fatalf("append beside the broken store: %v", err)
	}
	requireRisingNumbers(t, path, "first", "second")
}

func TestFilteredReadsReturnTheMatchingEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for i := range 24 {
		if err := s.Append(incrementalTestEvent(i)); err != nil {
			t.Fatal(err)
		}
	}
	keep := func(event *Event) bool { return event.WatchSend != nil }
	all, err := ReadEvents(path)
	if err != nil {
		t.Fatal(err)
	}
	var want []Event
	for i := range all {
		if keep(&all[i]) {
			want = append(want, all[i])
		}
	}

	fromStore, err := s.LoadEventsWhere(keep)
	if err != nil {
		t.Fatal(err)
	}
	fromPath, _, err := ReadEventsWhere(path, keep)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) == 0 || !reflect.DeepEqual(fromStore, want) || !reflect.DeepEqual(fromPath, want) {
		t.Fatalf("filtered reads returned %d and %d events, want the %d a full read matches", len(fromStore), len(fromPath), len(want))
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"kind\":17}\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadEventsWhere(keep); err == nil {
		t.Error("the store's filtered read accepted a damaged journal")
	}
	if _, _, err := ReadEventsWhere(path, keep); err == nil {
		t.Error("the path's filtered read accepted a damaged journal")
	}
}

func TestStoreCutsZeroBytesAtTheEnd(t *testing.T) {
	record := func(jobID string) Event {
		return Event{Kind: EventJobStarted, JobID: jobID, Type: JobShell}
	}
	for _, tc := range []struct {
		name string
		tail func(whole []byte) []byte
		jobs int
	}{
		{"after the last record", func(whole []byte) []byte { return whole }, 2},
		{"after a record without its newline", func(whole []byte) []byte { return whole[:len(whole)-1] }, 2},
		{"after a torn record", func(whole []byte) []byte { return whole[:len(whole)-9] }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, err := OpenNoSync(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"job-1", "job-2"} {
				if err := store.Append(record(id)); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			whole, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(bytes.Clone(tc.tail(whole)), make([]byte, 5000)...), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, diagnostics, err := ReadEventsWhere(path, func(*Event) bool { return true }); err != nil || !diagnostics.TornTail {
				t.Errorf("read before the repair: torn = %v, error = %v; want a torn tail", diagnostics.TornTail, err)
			}
			store, err = OpenNoSync(path)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = store.Close() }()
			if err := store.Append(record("job-3")); err != nil {
				t.Fatalf("append: %v", err)
			}
			events, err := ReadEvents(path)
			if err != nil {
				t.Fatalf("read after the append: %v", err)
			}
			if len(events) != tc.jobs+1 || events[tc.jobs].JobID != "job-3" {
				t.Fatalf("events = %+v, want the %d records and the new one", events, tc.jobs)
			}
		})
	}
}

// Zero bytes in front of a record are damage no append leaves, so nothing is
// cut.
func TestStoreKeepsZeroBytesBeforeARecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	damaged := append(make([]byte, 100), `{"seq":1,"kind":"job_started","job_id":"job-1"}`+"\n"...)
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	if store, err := OpenNoSync(path); err == nil {
		_ = store.Close()
		t.Fatal("a journal damaged before a record opened")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, damaged) {
		t.Fatal("the damaged journal changed")
	}
}

// A store that is open when the zero bytes appear cuts them when it is next asked
// for its boundary, and its own next append starts a line of its own. Bytes that
// no append leaves stay in front of zero bytes too, and the store then vouches
// for nothing behind its last record.
func TestCommittedJournalCutsZeroBytesAtTheEnd(t *testing.T) {
	const zeros = 3 * trailingLineChunk
	for _, tc := range []struct {
		name, before string
		stays        bool
	}{
		{name: "after the last record"},
		{name: "after a torn record", before: `{"seq":3,"kind":"job_sta`},
		{name: "after bytes that are no record", before: "xx", stays: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, err := OpenNoSync(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			for _, id := range []string{"job-1", "job-2"} {
				if err := store.Append(Event{Kind: EventJobStarted, JobID: id, Type: JobShell}); err != nil {
					t.Fatal(err)
				}
			}
			committed, err := store.CommittedJournal(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write(append([]byte(tc.before), make([]byte, zeros)...)); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}

			after, err := store.CommittedJournal(context.Background())
			if err != nil {
				t.Fatalf("boundary over the zero bytes: %v", err)
			}
			want := committed.Size
			if tc.stays {
				want += int64(len(tc.before)) + zeros
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != want || after.Size != want {
				t.Fatalf("the journal holds %d bytes and its boundary is %d, want %d", info.Size(), after.Size, want)
			}
			if store.sampled == tc.stays {
				t.Fatalf("sampled = %t, want %t", store.sampled, !tc.stays)
			}
			if tc.stays {
				return
			}
			if err := store.Append(Event{Kind: EventJobStarted, JobID: "job-3", Type: JobShell}); err != nil {
				t.Fatalf("append: %v", err)
			}
			events, err := ReadEvents(path)
			if err != nil {
				t.Fatalf("read after the append: %v", err)
			}
			if len(events) != 3 || events[2].JobID != "job-3" || events[2].Seq != 3 {
				t.Fatalf("events = %+v, want the two records and the new one", events)
			}
		})
	}
}

func TestReadPageResumesAtNonzeroOffsetAndFoldsCompleteHistory(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	var data []byte
	source := []Event{{Seq: 1, Kind: EventJobStarted, JobID: "job_a", Type: JobShell, OwnerSessionID: "owner", Command: strings.Repeat("x", 511)}, {Seq: 2, Kind: EventJobFinished, JobID: "job_a", Status: StatusCompleted}}
	for _, event := range source {
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, raw...)
		data = append(data, '\n')
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var cursor PageCursor
	var got []Event
	for range 100 {
		before := cursor.Journal.Offset
		page, complete, err := ReadPage(t.Context(), path, &cursor, 37, 1)
		if err != nil {
			t.Fatal(err)
		}
		if cursor.Journal.Offset-before > 37 || len(page) > 1 {
			t.Fatal("page exceeded input/work limits")
		}
		got = append(got, page...)
		if complete {
			break
		}
		if cursor.Journal.Offset <= before {
			t.Fatal("cold continuation stalled")
		}
	}
	if !reflect.DeepEqual(got, source) {
		t.Fatalf("read events=%d, want %d", len(got), len(source))
	}
	if record := Fold(got)["job_a"]; record.Status != StatusCompleted || record.Command != source[0].Command {
		t.Fatalf("record=%+v", record)
	}
	before := cursor
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := ReadPage(ctx, path, &cursor, 37, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v", err)
	}
	if !reflect.DeepEqual(cursor, before) {
		t.Fatal("cancellation changed cursor")
	}
}

func TestReadPageRetainsIncompleteTailUntilAppend(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	prefix := []byte(`{"seq":1,"kind":"job_started","job_id":"job_tail"`)
	if err := os.WriteFile(path, prefix, 0o600); err != nil {
		t.Fatal(err)
	}
	var cursor PageCursor
	if events, complete, err := ReadPage(t.Context(), path, &cursor, 4096, 20); err != nil || complete || len(events) != 0 {
		t.Fatalf("events=%v complete=%v error=%v", events, complete, err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("}\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	events, complete, err := ReadPage(t.Context(), path, &cursor, 4096, 20)
	if err != nil || !complete || len(events) != 1 || events[0].JobID != "job_tail" {
		t.Fatalf("events=%v complete=%v error=%v", events, complete, err)
	}
}
