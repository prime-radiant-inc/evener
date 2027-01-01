package delegatestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func writeFoldCacheJournal(t *testing.T, path string, events ...Event) {
	t.Helper()
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, _, err := store.AppendBatch(make(State), events); err != nil {
		_ = store.Close()
		t.Fatalf("AppendBatch: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// setFoldCacheMTime pins real journal writes to deterministic timestamps so
// incremental replay does not depend on filesystem clock granularity.
func setFoldCacheMTime(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatalf("set journal mtime: %v", err)
	}
}

func TestFoldCacheExtendsAppendedEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	state := make(State)
	if _, state, err = store.AppendBatch(state, []Event{createdEvent("dlg_a", "")}); err != nil {
		t.Fatalf("AppendBatch create: %v", err)
	}
	firstMTime := time.Unix(1_700_000_000, 0).UTC()
	setFoldCacheMTime(t, path, firstMTime)

	cache := NewFoldCache(4)
	var offsets []int64
	scans := 0
	scan := func(ctx context.Context, path string, fromOffset int64, limits ScanLimits) ([]Event, int64, ReadDiagnostics, error) {
		scans++
		offsets = append(offsets, fromOffset)
		return ScanEventsFrom(ctx, path, fromOffset, limits)
	}

	first, err := cache.Load(context.Background(), path, scan)
	if err != nil {
		t.Fatalf("first Load: %v", err)
	}
	if first.Absent || first.Epoch != 0 || first.TornTail {
		t.Fatalf("first snapshot absent=%t epoch=%d tornTail=%t, want present, epoch 0, complete", first.Absent, first.Epoch, first.TornTail)
	}
	if first.State["dlg_a"] == nil {
		t.Fatalf("first snapshot state = %+v, want dlg_a", first.State)
	}
	if scans != 1 || len(offsets) != 1 || offsets[0] != 0 {
		t.Fatalf("first Load scans=%d offsets=%v, want one scan from byte 0", scans, offsets)
	}

	if _, _, err := store.AppendBatch(state, []Event{startedEvent("dlg_a", 1, TriggerInitial)}); err != nil {
		t.Fatalf("AppendBatch start: %v", err)
	}
	setFoldCacheMTime(t, path, firstMTime.Add(2*time.Second))
	second, err := cache.Load(context.Background(), path, scan)
	if err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if second.Absent || second.Epoch != 0 || second.TornTail {
		t.Fatalf("second snapshot absent=%t epoch=%d tornTail=%t, want present, epoch 0, complete", second.Absent, second.Epoch, second.TornTail)
	}
	aggregate := second.State["dlg_a"]
	if aggregate == nil || aggregate.Generation != 1 || aggregate.Phase != PhaseRunning || !aggregate.CurrentRunOpen {
		t.Fatalf("second snapshot dlg_a = %+v, want running generation 1", aggregate)
	}
	if scans != 2 || len(offsets) != 2 || offsets[1] <= 0 {
		t.Fatalf("second Load scans=%d offsets=%v, want one resumed scan past byte 0", scans, offsets)
	}
}

func TestFoldCacheKeepsPriorSnapshotIndependent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	state := make(State)
	if _, state, err = store.AppendBatch(state, []Event{
		createdEvent("dlg_parent", ""),
		createdEvent("dlg_child", "dlg_parent"),
		createdEvent("dlg_other", ""),
	}); err != nil {
		t.Fatalf("AppendBatch create: %v", err)
	}
	firstMTime := time.Unix(1_700_000_000, 0).UTC()
	setFoldCacheMTime(t, path, firstMTime)

	cache := NewFoldCache(4)
	first, err := cache.Load(context.Background(), path, ScanEventsFrom)
	if err != nil {
		t.Fatalf("first Load: %v", err)
	}
	priorParent, priorChild, priorOther := first.State["dlg_parent"], first.State["dlg_child"], first.State["dlg_other"]
	if priorParent == nil || priorChild == nil || priorOther == nil {
		t.Fatalf("first snapshot state = %+v, want parent, child and other delegates", first.State)
	}

	if _, _, err := store.AppendBatch(state, []Event{
		createdEvent("dlg_new", "dlg_parent"),
		{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_child", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
	}); err != nil {
		t.Fatalf("AppendBatch extend: %v", err)
	}
	setFoldCacheMTime(t, path, firstMTime.Add(2*time.Second))
	second, err := cache.Load(context.Background(), path, ScanEventsFrom)
	if err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if _, existed := first.State["dlg_new"]; existed || len(first.State) != 3 {
		t.Fatalf("extending wrote into the prior snapshot's map: %+v", first.State)
	}
	if first.State["dlg_child"] != priorChild || priorChild.NeedsAttention {
		t.Fatalf("extending mutated the prior snapshot's touched aggregate: %+v", priorChild)
	}
	if second.State["dlg_child"] == priorChild || !second.State["dlg_child"].NeedsAttention {
		t.Fatalf("extension did not clone the touched aggregate: prior=%+v next=%+v", priorChild, second.State["dlg_child"])
	}
	if second.State["dlg_parent"] != priorParent || second.State["dlg_other"] != priorOther {
		t.Fatalf("extension copied untouched aggregates instead of sharing them: parent shared=%t other shared=%t",
			second.State["dlg_parent"] == priorParent, second.State["dlg_other"] == priorOther)
	}
}

func TestFoldCacheReportsAbsenceAndDeletionEpoch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	cache := NewFoldCache(4)

	missing, err := cache.Load(context.Background(), path, ScanEventsFrom)
	if err != nil {
		t.Fatalf("Load missing journal: %v", err)
	}
	if !missing.Absent || missing.Epoch != 0 || len(missing.State) != 0 || missing.TornTail {
		t.Fatalf("missing snapshot = %+v, want absent at epoch 0 with no state", missing)
	}

	writeFoldCacheJournal(t, path, createdEvent("dlg_a", ""))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	present, err := cache.Load(context.Background(), path, ScanEventsFrom)
	if err != nil {
		t.Fatalf("Load present journal: %v", err)
	}
	if present.Absent || present.Epoch != 0 || present.State["dlg_a"] == nil || present.TornTail {
		t.Fatalf("present snapshot = %+v, want dlg_a at epoch 0", present)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove journal: %v", err)
	}
	gone, err := cache.Load(context.Background(), path, ScanEventsFrom)
	if err != nil {
		t.Fatalf("Load removed journal: %v", err)
	}
	if !gone.Absent || gone.Epoch == present.Epoch || len(gone.State) != 0 {
		t.Fatalf("removed snapshot = %+v, want absence advancing the epoch from %d", gone, present.Epoch)
	}
	goneAgain, err := cache.Load(context.Background(), path, ScanEventsFrom)
	if err != nil {
		t.Fatalf("Load still-removed journal: %v", err)
	}
	if !goneAgain.Absent || goneAgain.Epoch != gone.Epoch {
		t.Fatalf("repeated absence snapshot = %+v, want absence at epoch %d", goneAgain, gone.Epoch)
	}

	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("restore journal: %v", err)
	}
	restored, err := cache.Load(context.Background(), path, ScanEventsFrom)
	if err != nil {
		t.Fatalf("Load restored journal: %v", err)
	}
	if restored.Absent || restored.Epoch != gone.Epoch || restored.State["dlg_a"] == nil {
		t.Fatalf("restored snapshot = %+v, want dlg_a keeping the deletion epoch %d", restored, gone.Epoch)
	}
}

func TestFoldCacheReportsTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	writeFoldCacheJournal(t, path, createdEvent("dlg_a", ""))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := f.WriteString(`{"events":[{"kind"`); err != nil {
		_ = f.Close()
		t.Fatalf("append torn tail: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close journal: %v", err)
	}

	cache := NewFoldCache(4)
	got, err := cache.Load(context.Background(), path, ScanEventsFrom)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !got.TornTail || got.Absent || got.State["dlg_a"] == nil {
		t.Fatalf("snapshot = %+v, want dlg_a with a torn tail reported", got)
	}
}

func TestFoldCacheRejectsSequenceGapAfterExtension(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	writeFoldCacheJournal(t, path, createdEvent("dlg_a", ""))
	firstMTime := time.Unix(1_700_000_000, 0).UTC()
	setFoldCacheMTime(t, path, firstMTime)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var offsets []int64
	scan := func(ctx context.Context, path string, fromOffset int64, limits ScanLimits) ([]Event, int64, ReadDiagnostics, error) {
		offsets = append(offsets, fromOffset)
		return ScanEventsFrom(ctx, path, fromOffset, limits)
	}
	cache := NewFoldCache(4)
	if _, err := cache.Load(context.Background(), path, scan); err != nil {
		t.Fatalf("first Load: %v", err)
	}
	if len(offsets) != 1 || offsets[0] != 0 {
		t.Fatalf("first Load offsets = %v, want one scan from byte 0", offsets)
	}

	event := createdEvent("dlg_b", "")
	event.Seq = 3
	line, err := json.Marshal(batchRecord{Events: []Event{event}})
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		t.Fatalf("append batch: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close journal: %v", err)
	}
	setFoldCacheMTime(t, path, firstMTime.Add(2*time.Second))
	got, err := cache.Load(context.Background(), path, scan)
	if len(offsets) != 2 || offsets[1] != before.Size() {
		t.Fatalf("gap Load scan offsets = %v, want second scan from incremental offset %d", offsets, before.Size())
	}
	if err == nil {
		t.Fatalf("Load accepted a delta starting at sequence %d after one folded event", event.Seq)
	}
	if got.State != nil || got.Epoch != 0 || got.Absent || got.TornTail {
		t.Fatalf("failed Load = %+v, want no snapshot", got)
	}
}

func TestFoldCachePropagatesScanLimitsAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	event := createdEvent("dlg_a", "")
	event.Created.Descriptor.Task = strings.Repeat("x", 256)
	writeFoldCacheJournal(t, path, event)
	cache := NewFoldCache(4)

	limitedScan := func(ctx context.Context, path string, fromOffset int64, limits ScanLimits) ([]Event, int64, ReadDiagnostics, error) {
		limits.MaxLineBytes = 32
		return ScanEventsFrom(ctx, path, fromOffset, limits)
	}
	got, err := cache.Load(context.Background(), path, limitedScan)
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("Load error = %v, want ErrLineTooLong", err)
	}
	if got.State != nil || got.Epoch != 0 || got.Absent || got.TornTail {
		t.Fatalf("failed Load = %+v, want no snapshot", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err = cache.Load(ctx, path, ScanEventsFrom)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Load error = %v, want context.Canceled", err)
	}
	if got.State != nil || got.Epoch != 0 || got.Absent || got.TornTail {
		t.Fatalf("canceled Load = %+v, want no snapshot", got)
	}
}

// replayReference is the semantic contract Fold must match: a replay that
// repeatedly applies the shipped public Apply. Apply is now touched-only — it
// clones, diffs and, on a rejected event, restores exactly the aggregates an
// event can reach — so this reference is the real contract, not the full-clone
// strawman the branch first compared against. Fold may only differ in mutating
// its own unpublished state in place instead of through that transaction copy.
func replayReference(events []Event) (State, error) {
	state := make(State)
	for i, event := range events {
		if event.Seq != uint64(i+1) {
			return nil, fmt.Errorf("delegate event sequence %d, want %d", event.Seq, i+1)
		}
		if err := Apply(state, event); err != nil {
			return nil, fmt.Errorf("delegate event %d: %w", event.Seq, err)
		}
	}
	return state, nil
}

func replayRegressionEvents() []Event {
	packet := reportedPacket("opaque-result")
	events := []Event{
		createdEventWithReferenceDescriptor("dlg_parent"),
		createdEvent("dlg_child", "dlg_parent"),
		createdEvent("dlg_other", ""),
		startedEvent("dlg_parent", 1, TriggerOwnerInput),
		preparedEvent("dlg_parent", 1, packet),
		finishedEvent("dlg_parent", 1, OutcomeCompleted, DispositionReported, "dlg_parent/delivery/1", nil),
		{Kind: EventDelegateDeliveryAcknowledged, DelegateID: "dlg_parent", DeliveryAcknowledged: &DeliveryAcknowledged{DeliveryID: "dlg_parent/delivery/1"}},
		{Kind: EventDelegateAttentionChanged, DelegateID: "dlg_child", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: true}},
		startedEvent("dlg_child", 1, TriggerOwnerInput),
		stopRequestedEvent("dlg_parent"),
		finishedEvent("dlg_child", 1, OutcomeStopped, DispositionTerminalError, "", stoppedPacket()),
		{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_parent", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: 10}},
		{Kind: EventDelegateResumabilityClosed, DelegateID: "dlg_other", ResumabilityClosed: &ResumabilityClosed{Reason: "opaque-reason"}},
	}
	for i := range events {
		events[i].Seq = uint64(i + 1)
	}
	return events
}

func TestFoldReplayMatchesTransactionalReference(t *testing.T) {
	events := replayRegressionEvents()
	for end := 0; end <= len(events); end++ {
		t.Run(strconv.Itoa(end), func(t *testing.T) {
			want, err := replayReference(events[:end])
			if err != nil {
				t.Fatalf("reference fixture: %v", err)
			}
			got, err := Fold(events[:end])
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatal("replay state/revisions differ from transactional reference")
			}
		})
	}
	for _, mutate := range []struct {
		name   string
		change func([]Event)
	}{
		{"sequence", func(events []Event) { events[3].Seq++ }},
		{"envelope", func(events []Event) { events[3].RunStarted = nil }},
		{"generation", func(events []Event) { events[3].RunStarted.Generation++ }},
		{"late stop failure", func(events []Event) { events[10].RunFinished.ObserverCallbackDelivered = true }},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			events := replayRegressionEvents()
			mutate.change(events)
			want, wantErr := replayReference(events)
			got, gotErr := Fold(events)
			if wantErr == nil || gotErr == nil || wantErr.Error() != gotErr.Error() || got != nil || want != nil {
				t.Fatalf("got error=%v stateNil=%t; reference error=%v", gotErr, got == nil, wantErr)
			}
		})
	}
}

func TestFoldReplayOwnsInputAndIndependentResults(t *testing.T) {
	events := replayRegressionEvents()[:6]
	first, err := Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	want, err := replayReference(events)
	if err != nil {
		t.Fatal(err)
	}
	first["dlg_parent"].Descriptor.Config.SkillsDirs[0] = "changed"
	first["dlg_parent"].LatestPacket.Message[1] = 'X'
	first["dlg_parent"].PendingDeliveries[0].Packet.StructuredResult[1] = 'X'
	if !reflect.DeepEqual(second, want) {
		t.Fatal("separate fold results share mutable storage")
	}
	after, err := replayReference(events)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, want) {
		t.Fatal("fold result aliases input event storage")
	}
	events[0].Created.Descriptor.ToolNameCeiling[0] = "changed"
	events[4].TerminalPrepared.Packet.Message[1] = 'Y'
	if !reflect.DeepEqual(second, want) {
		t.Fatal("input mutation changed accepted replay state")
	}
}

func TestApplyLateFailureStillAtomic(t *testing.T) {
	events := replayRegressionEvents()
	state, err := replayReference(events[:10])
	if err != nil {
		t.Fatal(err)
	}
	// cloneState is not a faithful snapshot for this comparison: it normalizes a
	// nil PendingDeliveries slice to an empty one, while the Apply reference
	// (correctly) leaves untouched aggregates' slices nil. An independent replay
	// of the same events is a nil-faithful value copy to diff against.
	before, err := replayReference(events[:10])
	if err != nil {
		t.Fatal(err)
	}
	bad := events[10]
	bad.RunFinished.ObserverCallbackDelivered = true
	if err := Apply(state, bad); err == nil {
		t.Fatal("invalid stopped observer callback accepted")
	}
	if !reflect.DeepEqual(state, before) {
		t.Fatal("failed Apply published partial mutation")
	}
}

func TestFoldReplayAvoidsTransactionalCopies(t *testing.T) {
	events := replayRegressionEvents()
	run := func(fold func([]Event) (State, error)) float64 {
		return testing.AllocsPerRun(1, func() {
			if _, err := fold(events); err != nil {
				t.Fatal(err)
			}
		})
	}
	reference := run(replayReference)
	got := run(Fold)
	if got >= reference {
		t.Fatalf("replay allocations=%g; Apply replay=%g; unpublished replay should avoid the per-event transaction copies Apply makes", got, reference)
	}
}

func TestApplyProjectionRevisionUsesOriginalState(t *testing.T) {
	seed := []Event{createdEvent("dlg_target", "")}
	seed[0].Seq = 1
	got, err := replayReference(seed)
	if err != nil {
		t.Fatal(err)
	}
	want, err := replayReference(seed)
	if err != nil {
		t.Fatal(err)
	}
	// Seed independently, then install a caller-owned nonnil empty slice.
	// Cloning after this assignment would erase the boundary under test.
	got["dlg_target"].Descriptor.FrozenSkillNames = []string{}
	want["dlg_target"].Descriptor.FrozenSkillNames = []string{}
	beforeRevision := want["dlg_target"].ProjectionRevision
	event := Event{Seq: 2, Kind: EventDelegateAttentionChanged, DelegateID: "dlg_target", AttentionChanged: &DelegateAttentionChanged{NeedsAttention: false}}
	if err := Apply(want, event); err != nil {
		t.Fatal(err)
	}
	if err := Apply(got, event); err != nil {
		t.Fatal(err)
	}
	if want["dlg_target"].ProjectionRevision != beforeRevision+1 {
		t.Fatal("reference did not observe descriptor normalization")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Apply differs from reference: revision=%d, want %d; complete states equal=false", got["dlg_target"].ProjectionRevision, want["dlg_target"].ProjectionRevision)
	}
}
