package delegatestore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
