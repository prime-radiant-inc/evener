package delegatestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/task"
)

func TestStoreAppendBatchIsOneCrashAtomicLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions", "root", "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	callerState := make(State)
	created := createdEventWithReferenceDescriptor("dlg_alpha")
	assigned, accepted, err := store.AppendBatch(callerState, []Event{
		created,
		startedEvent("dlg_alpha", 1, TriggerInitial),
	})
	if err != nil {
		t.Fatalf("AppendBatch: %v", err)
	}
	if len(assigned) != 2 || assigned[0].Seq != 1 || assigned[1].Seq != 2 {
		t.Fatalf("assigned events = %#v, want contiguous seq 1,2", assigned)
	}
	if len(callerState) != 0 {
		t.Fatalf("caller state mutated: %#v", callerState)
	}
	if aggregate := accepted["dlg_alpha"]; aggregate == nil || !aggregate.CurrentRunOpen || aggregate.Generation != 1 {
		t.Fatalf("accepted aggregate = %#v, want open generation 1", aggregate)
	}
	wantTaskTemplates := append([]task.TaskTemplate(nil), accepted["dlg_alpha"].Descriptor.TaskTemplates...)
	wantToolNameCeiling := append([]string(nil), accepted["dlg_alpha"].Descriptor.ToolNameCeiling...)
	created.Created.Descriptor.TaskTemplates[0].Prompt = "caller-mutated"
	created.Created.Descriptor.ToolNameCeiling[0] = "caller-mutated"
	if got := accepted["dlg_alpha"].Descriptor.TaskTemplates; !reflect.DeepEqual(got, wantTaskTemplates) {
		t.Fatalf("accepted task templates aliased caller mutation: got %#v want %#v", got, wantTaskTemplates)
	}
	if got := accepted["dlg_alpha"].Descriptor.ToolNameCeiling; !reflect.DeepEqual(got, wantToolNameCeiling) {
		t.Fatalf("accepted tool name ceiling aliased caller mutation: got %#v want %#v", got, wantToolNameCeiling)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 2 {
		t.Fatalf("log lines = %d, want version plus one batch\n%s", len(lines), raw)
	}
	var batch batchRecord
	if err := json.Unmarshal(lines[1], &batch); err != nil {
		t.Fatalf("decode batch line: %v", err)
	}
	if len(batch.Events) != 2 {
		t.Fatalf("batch events = %d, want 2", len(batch.Events))
	}

	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	events, err := reopened.Load()
	if err != nil {
		t.Fatalf("Load reopened: %v", err)
	}
	replayed, err := Fold(events)
	if err != nil {
		t.Fatalf("Fold reopened: %v", err)
	}
	if !reflect.DeepEqual(replayed, accepted) {
		t.Fatalf("reopened state differs:\n got %#v\nwant %#v", replayed, accepted)
	}
	aggregate := replayed["dlg_alpha"]
	if aggregate == nil || aggregate.Descriptor.SharedTaskStoreOwnerSessionID != "root_session" {
		t.Fatalf("reopened shared task store owner = %#v, want root_session", aggregate)
	}
	if !reflect.DeepEqual(aggregate.Descriptor.Config, created.Created.Descriptor.Config) {
		t.Fatalf("reopened descriptor config = %#v, want %#v", aggregate.Descriptor.Config, created.Created.Descriptor.Config)
	}
	if !reflect.DeepEqual(aggregate.Descriptor.TaskTemplates, wantTaskTemplates) {
		t.Fatalf("reopened task templates = %#v, want %#v", aggregate.Descriptor.TaskTemplates, wantTaskTemplates)
	}
	if !reflect.DeepEqual(aggregate.Descriptor.ToolNameCeiling, wantToolNameCeiling) {
		t.Fatalf("reopened tool name ceiling = %#v, want %#v", aggregate.Descriptor.ToolNameCeiling, wantToolNameCeiling)
	}
}

func TestStoreRoundTripsCanonicalPacketAndTypedExhaustion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	_, state, err := store.AppendBatch(make(State), []Event{
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerInitial),
	})
	if err != nil {
		t.Fatalf("Append create/start: %v", err)
	}
	resumable := false
	packet := TerminalPacket{
		Kind:     PacketTerminalError,
		Message:  json.RawMessage(`"max_turns exhausted at limit 23"`),
		Warnings: []string{"terminal warning"},
		Metadata: json.RawMessage(`{"exhaustion_budget":"max_turns","exhaustion_limit":23,"resumable":false}`),
	}
	assigned, accepted, err := store.AppendBatch(state, []Event{
		preparedEvent("dlg_alpha", 1, packet),
		{
			Kind:       EventDelegateRunFinished,
			DelegateID: "dlg_alpha",
			RunFinished: &RunFinished{
				Generation: 1,
				Outcome: Outcome{
					Status:           OutcomeExhausted,
					Reason:           "turn_budget_exhausted",
					EndedAt:          time.Unix(23, 0).UTC(),
					ExhaustionBudget: ExhaustionBudgetTurns,
					ExhaustionLimit:  23,
					Resumable:        &resumable,
				},
				Disposition: DispositionTerminalError,
				DeliveryID:  "dlg_alpha/delivery/1",
			},
		},
		{
			Kind:               EventDelegateResumabilityClosed,
			DelegateID:         "dlg_alpha",
			ResumabilityClosed: &ResumabilityClosed{Reason: "turn_budget_exhausted"},
		},
	})
	if err != nil {
		t.Fatalf("Append terminal batch: %v", err)
	}
	packet.Warnings[0] = "caller mutation"
	packet.Metadata[2] = 'x'
	resumable = true
	if got := assigned[1].RunFinished.Outcome.Resumable; got == nil || *got {
		t.Fatalf("assigned terminal event aliased caller resumability: %v", got)
	}
	if got := accepted["dlg_alpha"]; got.Phase != PhaseClosed || got.LatestOutcome == nil || got.LatestOutcome.Resumable == nil || *got.LatestOutcome.Resumable || got.PendingDeliveries[0].Packet.Warnings[0] != "terminal warning" || !json.Valid(got.PendingDeliveries[0].Packet.Metadata) {
		t.Fatalf("accepted terminal aggregate aliased caller data: %#v", got)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	events, err := reopened.Load()
	if err != nil {
		t.Fatalf("Load reopened: %v", err)
	}
	replayed, err := Fold(events)
	if err != nil {
		t.Fatalf("Fold reopened: %v", err)
	}
	if !reflect.DeepEqual(replayed, accepted) {
		t.Fatalf("replayed terminal aggregate differs:\n got %#v\nwant %#v", replayed["dlg_alpha"], accepted["dlg_alpha"])
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	return raw
}

// An update survives the journal: written, reopened and folded, it is the
// same pending delivery under the same id.
func TestStoreRoundTripsUpdatePosted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	appended, _, err := store.AppendBatch(make(State), []Event{
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerOwnerInput),
		updatePostedEvent("dlg_alpha", 1, "which table?"),
	})
	if err != nil {
		t.Fatalf("AppendBatch: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	events, err := ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	state, err := Fold(events)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	want := []PendingDelivery{{
		DeliveryID: UpdateDeliveryID("dlg_alpha", appended[2].Seq),
		Generation: 1,
		Packet:     TerminalPacket{Kind: PacketUpdate, Message: json.RawMessage(`"which table?"`)},
	}}
	if got := state["dlg_alpha"].PendingDeliveries; !reflect.DeepEqual(got, want) {
		t.Fatalf("folded pending deliveries = %#v, want %#v", got, want)
	}
}

func TestStoreAppendBatchEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	assigned, accepted, err := store.AppendBatch(make(State), nil)
	if err != nil {
		t.Fatalf("AppendBatch empty: %v", err)
	}
	if len(assigned) != 0 {
		t.Fatalf("assigned = %#v, want empty", assigned)
	}
	if accepted == nil {
		t.Fatalf("accepted = nil, want empty state")
	}
	if got := stateJSON(t, accepted); got != "{}" {
		t.Fatalf("accepted state = %s, want {}", got)
	}
	if got := mustReadFile(t, path); !bytes.Equal(got, []byte(journalHeader)) {
		t.Fatalf("log bytes after empty batch = %q, want header %q", got, journalHeader)
	}
	if store.seq != 0 {
		t.Fatalf("store seq after empty batch = %d, want 0", store.seq)
	}
}

// A log whose events decode but do not reconstruct must never pass the
// retirement check, which is the last strict read before a store is let go.
func TestStoreRetirementRefusesALogThatDoesNotFold(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// Write a valid batch with an orphan finished event (no preceding create).
	batchBytes, err := json.Marshal(batchRecord{Events: []Event{
		finishedEvent("dlg_orphan", 1, OutcomeCompleted, DispositionReported, "delivery/1", nil),
	}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	raw := append([]byte("{\"version\":1}\n"), batchBytes...)
	raw = append(raw, '\n')
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	events, err := store.Load()
	if err != nil || len(events) != 1 {
		t.Fatalf("Load = %d events, %v; want the one decodable event", len(events), err)
	}
	if err := store.CheckRetirementReady(); err == nil {
		t.Fatal("a log that does not fold passed the retirement check")
	}
}

// TestStoreAppendSingle covers the single-event Append wrapper.
func TestStoreAppendSingle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	assigned, accepted, err := store.Append(make(State), createdEvent("dlg_alpha", ""))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if assigned.Seq != 1 {
		t.Fatalf("assigned.Seq = %d, want 1", assigned.Seq)
	}
	if accepted["dlg_alpha"] == nil {
		t.Fatalf("accepted has no dlg_alpha")
	}
}

const journalHeader = "{\"version\":1}\n"

func openStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func recoveryStore(t *testing.T, raw []byte) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return &Store{path: path, f: file, ops: defaultFileOps()}, path
}

func orphanFinishedLog(t *testing.T) []byte {
	t.Helper()
	batchBytes, err := json.Marshal(batchRecord{Events: []Event{
		finishedEvent("dlg_orphan", 1, OutcomeCompleted, DispositionReported, "delivery/1", nil),
	}})
	if err != nil {
		t.Fatalf("marshal orphan batch: %v", err)
	}
	raw := append([]byte(journalHeader), batchBytes...)
	return append(raw, '\n')
}

func TestStoreAppendFaults(t *testing.T) {
	appendFailure := errors.New("injected append failure")
	syncFailure := errors.New("injected sync failure")
	writeFailure := errors.New("write failure")
	rollbackFailure := errors.New("rollback failure")
	syncCalls := 0

	for _, tc := range []struct {
		name            string
		inject          func(t *testing.T, store *Store)
		events          []Event
		wantErrContains string
		wantErrIs       []error
		wantRefused     bool
		after           func(t *testing.T, store *Store, path string)
	}{
		{
			name: "short write one byte short",
			inject: func(t *testing.T, store *Store) {
				t.Helper()
				store.ops.write = func(_ *os.File, data []byte) (int, error) {
					return len(data) - 1, nil
				}
			},
			events:          []Event{createdEvent("dlg_alpha", "")},
			wantErrContains: "short write",
		},
		{
			name: "short write half",
			inject: func(t *testing.T, store *Store) {
				t.Helper()
				store.ops.write = func(file *os.File, data []byte) (int, error) {
					return file.Write(data[:len(data)/2])
				}
			},
			events:    []Event{createdEvent("dlg_alpha", "")},
			wantErrIs: []error{io.ErrShortWrite},
		},
		{
			name: "partial write failure",
			inject: func(t *testing.T, store *Store) {
				t.Helper()
				store.ops.write = func(file *os.File, data []byte) (int, error) {
					n, err := file.Write(data[:len(data)/2])
					if err != nil {
						return n, err
					}
					return n, appendFailure
				}
			},
			events: []Event{
				createdEvent("dlg_alpha", ""),
				startedEvent("dlg_alpha", 1, TriggerInitial),
			},
			wantErrContains: "injected append failure",
			wantErrIs:       []error{appendFailure},
		},
		{
			name: "seek append start failure",
			inject: func(t *testing.T, store *Store) {
				t.Helper()
				if err := store.f.Close(); err != nil {
					t.Fatalf("pre-close file: %v", err)
				}
			},
			events:    []Event{createdEvent("dlg_alpha", "")},
			wantErrIs: []error{os.ErrClosed},
		},
		{
			name: "sync failure with successful rollback",
			inject: func(t *testing.T, store *Store) {
				t.Helper()
				store.ops.sync = func(file *os.File) error {
					syncCalls++
					if syncCalls == 1 {
						return syncFailure
					}
					return file.Sync()
				}
			},
			events: []Event{
				createdEvent("dlg_alpha", ""),
				startedEvent("dlg_alpha", 1, TriggerInitial),
			},
			wantErrContains: "injected sync failure",
			wantErrIs:       []error{syncFailure},
			after: func(t *testing.T, store *Store, path string) {
				t.Helper()
				if syncCalls != 2 {
					t.Fatalf("sync calls = %d, want failed append sync plus rollback sync", syncCalls)
				}
				store.ops.sync = func(file *os.File) error { return file.Sync() }
				if _, _, err := store.AppendBatch(make(State), []Event{createdEvent("dlg_alpha", "")}); err != nil {
					t.Fatalf("AppendBatch after successful rollback: %v", err)
				}
			},
		},
		{
			name: "rollback truncate failure",
			inject: func(t *testing.T, store *Store) {
				t.Helper()
				store.ops.write = func(*os.File, []byte) (int, error) { return 0, writeFailure }
				store.ops.truncate = func(*os.File, int64) error { return rollbackFailure }
			},
			events:      []Event{createdEvent("dlg_alpha", "")},
			wantErrIs:   []error{writeFailure, rollbackFailure},
			wantRefused: true,
		},
		{
			name: "rollback sync failure",
			inject: func(t *testing.T, store *Store) {
				t.Helper()
				store.ops.write = func(*os.File, []byte) (int, error) { return 0, writeFailure }
				store.ops.sync = func(*os.File) error { return rollbackFailure }
			},
			events:      []Event{createdEvent("dlg_alpha", "")},
			wantErrIs:   []error{writeFailure, rollbackFailure},
			wantRefused: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, path := openStore(t)
			state := make(State)
			tc.inject(t, store)

			_, accepted, err := store.AppendBatch(state, tc.events)
			if err == nil {
				t.Fatalf("AppendBatch error = nil, want failure")
			}
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("AppendBatch error = %v, want %q", err, tc.wantErrContains)
			}
			for _, target := range tc.wantErrIs {
				if !errors.Is(err, target) {
					t.Fatalf("AppendBatch error = %v, want %v", err, target)
				}
			}
			if accepted != nil {
				t.Fatalf("accepted state = %#v, want nil", accepted)
			}
			if got := mustReadFile(t, path); !bytes.Equal(got, []byte(journalHeader)) {
				t.Fatalf("log bytes after fault = %q, want header %q", got, journalHeader)
			}
			if store.seq != 0 {
				t.Fatalf("store seq after fault = %d, want 0", store.seq)
			}
			if got := store.refused != nil; got != tc.wantRefused {
				t.Fatalf("refused batch latched = %t, want %t", got, tc.wantRefused)
			}
			if got := stateJSON(t, state); got != "{}" {
				t.Fatalf("caller state after fault = %s, want {}", got)
			}
			if tc.after != nil {
				tc.after(t, store, path)
			}
		})
	}
}

func TestDecodeLog(t *testing.T) {
	batchBytes, err := json.Marshal(batchRecord{Events: sequence(
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerInitial),
	)})
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}
	unterminatedBatch := append([]byte(journalHeader), batchBytes...)

	for _, tc := range []struct {
		name            string
		raw             []byte
		tolerate        bool
		wantErrContains string
		wantAnyErr      bool
		wantEvents      int
	}{
		{
			name:            "empty input",
			wantErrContains: "missing version header",
		},
		{
			name:            "unterminated tail without tolerance",
			raw:             []byte("{\"version\":1}\n{\"events\":["),
			wantErrContains: "unterminated trailing batch",
		},
		{
			name:            "unterminated version header",
			raw:             []byte(`{"version":1}`),
			tolerate:        true,
			wantErrContains: "unterminated version header",
		},
		{
			name:       "only newlines",
			raw:        []byte("\n"),
			wantAnyErr: true,
		},
		{
			name:            "batch with no events",
			raw:             []byte("{\"version\":1}\n{\"events\":[]}\n"),
			wantErrContains: "no events",
		},
		{
			name:       "tolerate partial trailing batch",
			raw:        []byte("{\"version\":1}\n{\"events\":[{\"kind"),
			tolerate:   true,
			wantEvents: 0,
		},
		{
			name:       "tolerate complete unterminated batch",
			raw:        unterminatedBatch,
			tolerate:   true,
			wantEvents: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, err := decodeLog(tc.raw, tc.tolerate)
			if tc.wantErrContains != "" || tc.wantAnyErr {
				if err == nil {
					t.Fatalf("decodeLog error = nil, want failure")
				}
				if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("decodeLog error = %v, want %q", err, tc.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeLog: %v", err)
			}
			if len(events) != tc.wantEvents {
				t.Fatalf("decodeLog returned %d events, want %d", len(events), tc.wantEvents)
			}
		})
	}
}

func TestDecodeJSONLine(t *testing.T) {
	for _, tc := range []struct {
		name            string
		line            []byte
		wantErrContains string
	}{
		{
			name:            "multiple values",
			line:            []byte(`{"version":1}{"version":2}`),
			wantErrContains: "multiple JSON values",
		},
		{
			name: "malformed value",
			line: []byte(`{"version":}`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var header versionRecord
			err := decodeJSONLine(tc.line, &header)
			if err == nil {
				t.Fatalf("decodeJSONLine error = nil, want failure")
			}
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("decodeJSONLine error = %v, want %q", err, tc.wantErrContains)
			}
		})
	}
}

func TestStoreRefusesClosedAndUnbackedOperations(t *testing.T) {
	closedStore := func(t *testing.T) *Store {
		t.Helper()
		store, _ := openStore(t)
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return store
	}
	for _, tc := range []struct {
		name            string
		store           func(t *testing.T) *Store
		call            func(store *Store) error
		wantErrIs       error
		wantErrContains string
	}{
		{
			name:      "load on closed store",
			store:     closedStore,
			call:      func(store *Store) error { _, err := store.Load(); return err },
			wantErrIs: ErrStoreClosed,
		},
		{
			name:  "append batch on closed store",
			store: closedStore,
			call: func(store *Store) error {
				_, _, err := store.AppendBatch(make(State), []Event{createdEvent("dlg_alpha", "")})
				return err
			},
			wantErrIs: ErrStoreClosed,
		},
		{
			name:  "append on closed store",
			store: closedStore,
			call: func(store *Store) error {
				_, _, err := store.Append(make(State), createdEvent("dlg_alpha", ""))
				return err
			},
			wantErrIs: ErrStoreClosed,
		},
		{
			name:            "load with no file",
			store:           func(*testing.T) *Store { return &Store{} },
			call:            func(store *Store) error { _, err := store.Load(); return err },
			wantErrContains: "no file",
		},
		{
			name: "load with no file handle at a readable log",
			store: func(t *testing.T) *Store {
				t.Helper()
				open, path := openStore(t)
				if err := open.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				return &Store{path: path}
			},
			call:            func(store *Store) error { _, err := store.Load(); return err },
			wantErrContains: "no file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(tc.store(t))
			if err == nil {
				t.Fatalf("%s = nil, want failure", tc.name)
			}
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("%s = %v, want %v", tc.name, err, tc.wantErrIs)
			}
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("%s = %v, want %q", tc.name, err, tc.wantErrContains)
			}
		})
	}
}

func TestStoreClose(t *testing.T) {
	for _, tc := range []struct {
		name            string
		store           func(t *testing.T) *Store
		wantErrContains string
		wantErrNil      bool
		after           func(t *testing.T, store *Store)
	}{
		{
			name:       "nil file",
			store:      func(*testing.T) *Store { return &Store{closed: false, f: nil} },
			wantErrNil: true,
			after: func(t *testing.T, store *Store) {
				t.Helper()
				if err := store.Close(); err != nil {
					t.Fatalf("double Close: %v", err)
				}
			},
		},
		{
			name: "open store",
			store: func(t *testing.T) *Store {
				t.Helper()
				store, _ := openStore(t)
				return store
			},
			wantErrNil: true,
			after: func(t *testing.T, store *Store) {
				t.Helper()
				if err := store.Close(); err != nil {
					t.Fatalf("double Close: %v", err)
				}
			},
		},
		{
			name: "underlying file close error",
			store: func(t *testing.T) *Store {
				t.Helper()
				store, _ := openStore(t)
				if err := store.f.Close(); err != nil {
					t.Fatalf("pre-close file: %v", err)
				}
				return store
			},
			wantErrContains: "delegatestore: close",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store(t)
			err := store.Close()
			if tc.wantErrNil {
				if err != nil {
					t.Fatalf("Close: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("Close error = %v, want %q", err, tc.wantErrContains)
			}
			if tc.after != nil {
				tc.after(t, store)
			}
		})
	}
}

func TestOpenErrors(t *testing.T) {
	orphanLog := orphanFinishedLog(t)
	for _, tc := range []struct {
		name            string
		raw             []byte
		emptyPath       bool
		directory       bool
		wantErrContains string
	}{
		{name: "empty path", emptyPath: true, wantErrContains: "path is empty"},
		{name: "directory at log path", directory: true, wantErrContains: "delegatestore: open"},
		{name: "malformed terminated header", raw: []byte("{\"version\":}\n"), wantErrContains: "version header"},
		{name: "malformed terminated batch", raw: []byte("{\"version\":1}\n{\"events\":[}\n"), wantErrContains: "decode batch line"},
		{name: "unknown version", raw: []byte("{\"version\":2}\n"), wantErrContains: "version 2"},
		{name: "log that does not fold", raw: orphanLog, wantErrContains: "fold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := ""
			if tc.directory {
				path = filepath.Join(t.TempDir(), "delegates.jsonl")
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
			} else if !tc.emptyPath {
				path = filepath.Join(t.TempDir(), "delegates.jsonl")
				if err := os.WriteFile(path, tc.raw, 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			_, err := Open(path)
			if err == nil || !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("Open error = %v, want %q", err, tc.wantErrContains)
			}
			if tc.raw != nil {
				if got := mustReadFile(t, path); !bytes.Equal(got, tc.raw) {
					t.Fatalf("log bytes after failed Open = %q, want %q", got, tc.raw)
				}
			}
		})
	}
}

func TestStoreRecoveryFaults(t *testing.T) {
	tornBatch := append([]byte(journalHeader), []byte(`{"events":[{"kind`)...)
	seekSynced := false
	for _, tc := range []struct {
		name            string
		raw             []byte
		inject          func(t *testing.T, store *Store, path string)
		wantErrContains string
		wantErrIs       []error
		wantBytes       []byte
		after           func(t *testing.T, store *Store, path string)
	}{
		{
			name: "write version header write failure",
			raw:  []byte(`{"vers`),
			inject: func(t *testing.T, store *Store, path string) {
				t.Helper()
				store.ops.write = func(*os.File, []byte) (int, error) {
					return 0, errors.New("write failure")
				}
				store.ops.truncate = func(file *os.File, size int64) error { return file.Truncate(size) }
			},
			wantErrContains: "write version header",
			wantBytes:       []byte{},
		},
		{
			name: "sync version header failure",
			raw:  []byte(`{"vers`),
			inject: func(t *testing.T, store *Store, path string) {
				t.Helper()
				store.ops.sync = func(*os.File) error { return errors.New("sync failure") }
				store.ops.truncate = func(file *os.File, size int64) error { return file.Truncate(size) }
			},
			wantErrContains: "sync version header",
			wantBytes:       []byte(journalHeader),
		},
		{
			name: "truncate torn version header failure",
			raw:  []byte(`{"vers`),
			inject: func(t *testing.T, store *Store, path string) {
				t.Helper()
				store.ops.truncate = func(*os.File, int64) error { return errors.New("truncate failure") }
			},
			wantErrContains: "truncate torn version header",
			wantBytes:       []byte(`{"vers`),
		},
		{
			name: "truncate trailing batch failure",
			raw:  tornBatch,
			inject: func(t *testing.T, store *Store, path string) {
				t.Helper()
				store.ops.truncate = func(*os.File, int64) error { return errors.New("truncate failure") }
			},
			wantErrContains: "truncate unterminated trailing batch",
			wantBytes:       tornBatch,
		},
		{
			name: "sync trailing batch recovery failure",
			raw:  tornBatch,
			inject: func(t *testing.T, store *Store, path string) {
				t.Helper()
				store.ops.sync = func(*os.File) error { return errors.New("sync failure") }
			},
			wantErrContains: "sync trailing-batch recovery",
			wantBytes:       []byte(journalHeader),
		},
		{
			name: "seek end failure",
			raw:  tornBatch,
			inject: func(t *testing.T, store *Store, path string) {
				t.Helper()
				store.ops.sync = func(file *os.File) error {
					seekSynced = true
					return file.Close()
				}
			},
			wantErrIs: []error{os.ErrClosed},
			wantBytes: []byte(journalHeader),
			after: func(t *testing.T, store *Store, path string) {
				t.Helper()
				if !seekSynced {
					t.Fatal("recovery did not sync the truncated trailing batch before seeking")
				}
			},
		},
		{
			name: "read failure",
			raw:  []byte(journalHeader),
			inject: func(t *testing.T, store *Store, path string) {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatalf("Remove: %v", err)
				}
			},
			wantErrIs: []error{os.ErrNotExist},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, path := recoveryStore(t, tc.raw)
			tc.inject(t, store, path)
			err := store.initializeOrRecover()
			if err == nil {
				t.Fatalf("initializeOrRecover error = nil, want failure")
			}
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("initializeOrRecover error = %v, want %q", err, tc.wantErrContains)
			}
			for _, target := range tc.wantErrIs {
				if !errors.Is(err, target) {
					t.Fatalf("initializeOrRecover error = %v, want %v", err, target)
				}
			}
			if tc.wantBytes != nil {
				if got := mustReadFile(t, path); !bytes.Equal(got, tc.wantBytes) {
					t.Fatalf("log bytes after recovery fault = %q, want %q", got, tc.wantBytes)
				}
			}
			if tc.after != nil {
				tc.after(t, store, path)
			}
		})
	}
}

func TestOpenRecoversIncompleteTail(t *testing.T) {
	batchBytes, err := json.Marshal(batchRecord{Events: sequence(
		createdEvent("dlg_alpha", ""),
		startedEvent("dlg_alpha", 1, TriggerInitial),
	)})
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}
	unterminatedBatch := append([]byte(journalHeader), batchBytes...)
	tornBatch := append([]byte(journalHeader), []byte(`{"events":[{"kind`)...)

	for _, tc := range []struct {
		name       string
		raw        []byte
		wantBytes  []byte
		wantEvents int
		after      func(t *testing.T, store *Store, path string)
	}{
		{
			name:       "unterminated trailing batch",
			raw:        unterminatedBatch,
			wantBytes:  []byte(journalHeader),
			wantEvents: 0,
		},
		{
			name:       "torn version header",
			raw:        []byte(`{"vers`),
			wantBytes:  []byte(journalHeader),
			wantEvents: 0,
			after: func(t *testing.T, store *Store, path string) {
				t.Helper()
				assigned, _, err := store.Append(make(State), createdEvent("dlg_alpha", ""))
				if err != nil {
					t.Fatalf("Append after recovery: %v", err)
				}
				if assigned.Seq != 1 {
					t.Fatalf("assigned seq = %d, want 1", assigned.Seq)
				}
				if err := store.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				reopened, err := Open(path)
				if err != nil {
					t.Fatalf("reopen after recovery: %v", err)
				}
				t.Cleanup(func() { _ = reopened.Close() })
				events, err := reopened.Load()
				if err != nil {
					t.Fatalf("Load reopened: %v", err)
				}
				if len(events) != 1 || events[0].Seq != 1 || events[0].DelegateID != "dlg_alpha" {
					t.Fatalf("reopened events = %#v, want the single appended create", events)
				}
			},
		},
		{
			name:       "torn first batch",
			raw:        tornBatch,
			wantBytes:  []byte(journalHeader),
			wantEvents: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "delegates.jsonl")
			if err := os.WriteFile(path, tc.raw, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			store, err := Open(path)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if got := mustReadFile(t, path); !bytes.Equal(got, tc.wantBytes) {
				t.Fatalf("recovered bytes = %q, want %q", got, tc.wantBytes)
			}
			events, err := store.Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(events) != tc.wantEvents {
				t.Fatalf("events = %#v, want %d", events, tc.wantEvents)
			}
			if tc.after != nil {
				tc.after(t, store, path)
			}
		})
	}
}

func TestStoreLoadErrors(t *testing.T) {
	for _, tc := range []struct {
		name            string
		setup           func(t *testing.T, path string)
		wantErrContains string
		wantErrIs       []error
		wantBytes       []byte
	}{
		{
			name: "read failure",
			setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatalf("Remove: %v", err)
				}
			},
			wantErrIs: []error{os.ErrNotExist},
		},
		{
			name: "decode failure",
			setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("{\"version\":1}\n{\"events\":[}\n"), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			},
			wantErrContains: "decode batch",
			wantBytes:       []byte("{\"version\":1}\n{\"events\":[}\n"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, path := openStore(t)
			tc.setup(t, path)
			events, err := store.Load()
			if err == nil {
				t.Fatalf("Load = %#v, want failure", events)
			}
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("Load error = %v, want %q", err, tc.wantErrContains)
			}
			for _, target := range tc.wantErrIs {
				if !errors.Is(err, target) {
					t.Fatalf("Load error = %v, want %v", err, target)
				}
			}
			if tc.wantBytes != nil {
				if got := mustReadFile(t, path); !bytes.Equal(got, tc.wantBytes) {
					t.Fatalf("log bytes after failed Load = %q, want %q", got, tc.wantBytes)
				}
			}
		})
	}
}

func TestStoreAppendBatchRejections(t *testing.T) {
	for _, tc := range []struct {
		name            string
		state           State
		events          []Event
		preload         []Event
		wantSeq         uint64
		wantState       string
		wantErrContains string
		wantErrIs       []error
	}{
		{
			name:            "nil aggregate in supplied state",
			state:           State{"dlg_nil": nil},
			events:          []Event{createdEvent("dlg_test", "")},
			wantState:       `{"dlg_nil":null}`,
			wantErrContains: "aggregate is nil",
		},
		{
			name:      "finished event for missing delegate",
			state:     make(State),
			events:    []Event{finishedEvent("dlg_nonexistent", 1, OutcomeCompleted, DispositionReported, "delivery/1", nil)},
			wantState: `{}`,
			wantErrIs: []error{ErrDelegateNotFound},
		},
		{
			name:    "invalid generation in batch",
			preload: []Event{createdEvent("dlg_alpha", "")},
			wantSeq: 1,
			events: []Event{
				startedEvent("dlg_alpha", 1, TriggerOwnerInput),
				finishedEvent("dlg_alpha", 2, OutcomeCompleted, DispositionReported, "dlg_alpha/delivery/2", nil),
			},
			wantErrContains: "generation 2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, path := openStore(t)
			state := tc.state
			wantBytes := []byte(journalHeader)
			wantState := tc.wantState
			if len(tc.preload) > 0 {
				preload := sequence(append([]Event(nil), tc.preload...)...)
				for _, event := range preload {
					_, next, err := store.Append(state, event)
					if err != nil {
						t.Fatalf("append preload event: %v", err)
					}
					state = next
				}
				folded, err := Fold(preload)
				if err != nil {
					t.Fatalf("Fold preload: %v", err)
				}
				wantState = stateJSON(t, folded)
				batch, err := json.Marshal(batchRecord{Events: preload})
				if err != nil {
					t.Fatalf("marshal preload batch: %v", err)
				}
				wantBytes = append(wantBytes, batch...)
				wantBytes = append(wantBytes, '\n')
			}

			_, accepted, err := store.AppendBatch(state, tc.events)
			if err == nil {
				t.Fatalf("AppendBatch error = nil, want failure")
			}
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Fatalf("AppendBatch error = %v, want %q", err, tc.wantErrContains)
			}
			for _, target := range tc.wantErrIs {
				if !errors.Is(err, target) {
					t.Fatalf("AppendBatch error = %v, want %v", err, target)
				}
			}
			if accepted != nil {
				t.Fatalf("accepted state = %#v, want nil", accepted)
			}
			if got := mustReadFile(t, path); !bytes.Equal(got, wantBytes) {
				t.Fatalf("log bytes after rejected batch:\n got %q\nwant %q", got, wantBytes)
			}
			if store.seq != tc.wantSeq {
				t.Fatalf("store seq = %d, want %d", store.seq, tc.wantSeq)
			}
			if store.refused != nil {
				t.Fatalf("rejected batch left the store refusing later batches")
			}
			if got := stateJSON(t, state); got != wantState {
				t.Fatalf("caller state after rejection:\n got %s\nwant %s", got, wantState)
			}
		})
	}
}
