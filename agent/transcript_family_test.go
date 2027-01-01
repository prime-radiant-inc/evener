package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func delegateFamilyTestCreated(delegateID, childID, ownerID, harness string) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: delegateID,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID: childID,
			TranscriptRef:  "local:" + childID,
			OwnerSessionID: ownerID,
			Task:           "test work",
			AgentType:      "acp",
			ACPHarness:     harness,
			Resumable:      true,
		}},
	}
}

func delegateFamilyTestAdmission(digest string) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateAdmissionRecorded,
		DelegateID: "dlg-admission",
		AdmissionRecorded: &delegatestore.AdmissionRecorded{
			Operation: "start", Key: identifier.MustNewSessionID(), Digest: digest,
		},
	}
}

func appendDelegateFamilyTestEvents(t *testing.T, path string, state delegatestore.State, events ...delegatestore.Event) delegatestore.State {
	t.Helper()
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, next, err := store.AppendBatch(state, events)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return next
}

func TestDelegateFamilyJournalGrowth(t *testing.T) {
	for _, change := range []string{"append", "rewrite and grow", "invalid sequence"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			root, child := identifier.MustNewSessionID(), identifier.MustNewSessionID()
			path := schema.SessionDelegateJournalPath(dir, root)
			state := appendDelegateFamilyTestEvents(t, path, make(delegatestore.State),
				delegateFamilyTestCreated("first", child, root, "fixture"))
			appendDelegateFamilyTestEvents(t, path, state, delegateFamilyTestAdmission(strings.Repeat("x", 4<<20)))
			pauses := 0
			got, err := ScanDelegateFamilyJournal(t.Context(), dir, root, func() {
				pauses++
				if pauses > 4 {
					t.Fatal("scanner chased the writer")
				}
				if change == "rewrite and grow" && pauses == 1 {
					// Replace a claim the reader has already folded, preserving
					// line boundaries, sequence numbers and the inode.
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					data = bytes.ReplaceAll(data, []byte(child), []byte(identifier.MustNewSessionID()))
					if err := os.WriteFile(path, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				event := delegateFamilyTestAdmission("more")
				event.Seq = uint64(pauses + 2)
				if change == "invalid sequence" {
					event.Seq++
				}
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal(err)
				}
				err = json.NewEncoder(f).Encode(map[string]any{"events": []delegatestore.Event{event}})
				if err := errors.Join(err, f.Close()); err != nil {
					t.Fatal(err)
				}
			})
			if pauses == 0 {
				t.Fatal("journal did not grow during the scan")
			}
			if change == "append" {
				if err != nil || got.Torn || len(got.Edges) != 1 || got.Edges[0].ChildSessionID != child {
					t.Fatalf("growing journal: %+v, %v", got, err)
				}
			} else if err == nil || len(got.Edges) != 0 {
				t.Fatalf("unreliable evidence: %+v, %v", got, err)
			}
		})
	}
}

func TestReadDelegateFamilyJournal(t *testing.T) {
	t.Parallel()
	t.Run("missing journal", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		journal, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID)
		if err != nil {
			t.Fatalf("ReadDelegateFamilyJournal missing: %v", err)
		}
		if len(journal.Edges) != 0 || journal.Torn {
			t.Fatalf("missing journal = %+v, want empty complete journal", journal)
		}
		if _, err := os.Stat(schema.SessionDelegateJournalPath(stateDir, rootID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing journal read created a file: %v", err)
		}
		if _, err := os.Stat(schema.SessionsDir(stateDir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing journal read created the sessions directory: %v", err)
		}
	})

	t.Run("committed edges and torn tail", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(stateDir, rootID)
		appendDelegateFamilyTestEvents(t, path, make(delegatestore.State),
			delegateFamilyTestCreated("dlg-child", childID, rootID, "fixture"))

		journal, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID)
		if err != nil {
			t.Fatalf("ReadDelegateFamilyJournal committed: %v", err)
		}
		if journal.Torn {
			t.Fatal("committed journal reported torn tail")
		}
		if len(journal.Edges) != 1 {
			t.Fatalf("committed edges = %+v, want one", journal.Edges)
		}
		edge := journal.Edges[0]
		if edge.DelegateID != "dlg-child" || edge.ChildSessionID != childID ||
			edge.OwnerSessionID != rootID || edge.ACPHarness != "fixture" {
			t.Fatalf("committed edge = %+v", edge)
		}

		beforeBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(`{"events":[{"kind":"delegate_created","seq":2`); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		tornBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		tornInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(beforeBytes, tornBytes) {
			t.Fatal("fixture did not append a torn tail")
		}

		journal, err = ReadDelegateFamilyJournal(t.Context(), stateDir, rootID)
		if err != nil {
			t.Fatalf("ReadDelegateFamilyJournal torn: %v", err)
		}
		if !journal.Torn {
			t.Fatal("torn tail was not reported")
		}
		if len(journal.Edges) != 1 || journal.Edges[0].ChildSessionID != childID {
			t.Fatalf("torn journal committed edges = %+v", journal.Edges)
		}
		afterBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		afterInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(tornBytes, afterBytes) || tornInfo.Mode() != afterInfo.Mode() || tornInfo.ModTime() != afterInfo.ModTime() {
			t.Fatal("torn journal read repaired or mutated the journal")
		}
	})

	t.Run("reads the checked file after rename", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(stateDir, rootID)
		appendDelegateFamilyTestEvents(t, path, make(delegatestore.State),
			delegateFamilyTestCreated("dlg-child", childID, rootID, "fixture"))
		checked := false
		ctx := filecheck.With(t.Context(), func(name string, f *os.File) error {
			checked = name == path && f.Name() == path
			return os.Rename(path, path+".moved")
		})
		journal, err := ReadDelegateFamilyJournal(ctx, stateDir, rootID)
		if err != nil || !checked || len(journal.Edges) != 1 || journal.Edges[0].ChildSessionID != childID {
			t.Fatalf("checked = %t, journal after rename = %+v, %v", checked, journal, err)
		}
	})

	t.Run("corrupt journal", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(stateDir, rootID)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("not a delegate journal\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID); err == nil {
			t.Fatal("corrupt journal was accepted")
		}
	})

	t.Run("late claim beyond 64 MiB", func(t *testing.T) {
		dir := t.TempDir()
		root, child := identifier.MustNewSessionID(), identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(dir, root)
		appendDelegateFamilyTestEvents(t, path, make(delegatestore.State), delegateFamilyTestAdmission("first"))
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		padding := strings.Repeat(" ", 1<<20)
		for i := range 65 {
			event := delegateFamilyTestAdmission("digest")
			if i == 64 {
				event = delegateFamilyTestCreated("dlg-last", child, root, "fixture")
			}
			event.Seq = uint64(i + 2)
			if _, err := f.WriteString(padding); err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(f).Encode(map[string]any{"events": []delegatestore.Event{event}}); err != nil {
				t.Fatal(err)
			}
		}
		pauses := 0
		journal, err := ScanDelegateFamilyJournal(t.Context(), dir, root, func() { pauses++ })
		if pauses < 2 {
			t.Fatalf("only %d pauses", pauses)
		}
		if err != nil || journal.Torn || len(journal.Edges) != 1 || journal.Edges[0].ChildSessionID != child {
			t.Fatalf("late claim: %+v, %v", journal, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if got, err := ScanDelegateFamilyJournal(ctx, dir, root, cancel); !errors.Is(err, context.Canceled) || len(got.Edges) != 0 {
			t.Fatalf("canceled scan: %+v, %v", got, err)
		}
		got, err := ScanDelegateFamilyJournal(t.Context(), dir, root, func() {
			if _, err := f.WriteString(" "); err != nil {
				t.Fatal(err)
			}
		})
		if err == nil || len(got.Edges) != 0 {
			t.Fatalf("changed journal: %+v, %v", got, err)
		}
	})
	t.Run("long committed batch", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(stateDir, rootID)
		events := make([]delegatestore.Event, 0, 4097)
		for range 4097 {
			events = append(events, delegateFamilyTestAdmission("digest"))
		}
		appendDelegateFamilyTestEvents(t, path, make(delegatestore.State), events...)
		ctx := &agenttest.CountdownContext{Context: t.Context(), Allow: 100}
		if _, err := ReadDelegateFamilyJournal(ctx, stateDir, rootID); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation during batch: %v", err)
		}
		journal, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID)
		if err != nil || journal.Torn || len(journal.Edges) != 0 {
			t.Fatalf("long batch: %+v, %v", journal, err)
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		padding := strings.Repeat(" ", 1<<20)
		for range 65 {
			if _, err := f.WriteString(padding); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID); err != nil || !got.Torn || len(got.Edges) != 0 {
			t.Errorf("wide torn tail: %+v, %v", got, err)
		}
		child := identifier.MustNewSessionID()
		last := delegateFamilyTestCreated("dlg-last", child, rootID, "fixture")
		last.Seq = uint64(len(events) + 1)
		if err := json.NewEncoder(f).Encode(map[string]any{"events": []delegatestore.Event{last}}); err != nil {
			t.Fatal(err)
		}
		pauses := 0
		got, err := ScanDelegateFamilyJournal(t.Context(), stateDir, rootID, func() { pauses++ })
		if err != nil || got.Torn || len(got.Edges) != 1 || got.Edges[0].ChildSessionID != child || pauses < 2 {
			t.Fatalf("wide committed batch: %+v, %d pauses, %v", got, pauses, err)
		}
	})

	t.Run("repeated activity and late creation", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(stateDir, rootID)
		events := []delegatestore.Event{delegateFamilyTestCreated("dlg-first", identifier.MustNewSessionID(), rootID, "fixture")}
		events[0].Created.Descriptor.Task = string(bytes.Repeat([]byte("work"), 40000))
		for i := range 8192 {
			events = append(events, delegatestore.Event{
				Kind:             delegatestore.EventDelegateAttentionChanged,
				DelegateID:       "dlg-first",
				AttentionChanged: &delegatestore.DelegateAttentionChanged{NeedsAttention: i%2 != 0},
			})
		}
		last := identifier.MustNewSessionID()
		child := delegateFamilyTestCreated("dlg-last", last, rootID, "fixture")
		child.Created.Descriptor.ParentDelegateID = "dlg-first"
		child.Created.Descriptor.VisibleSessionID = rootID
		full := appendDelegateFamilyTestEvents(t, path, make(delegatestore.State), append(events, child)...)
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		family, _, err := delegatestore.FoldFamilyFile(t.Context(), f, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !family["dlg-first"].NeedsAttention || !full["dlg-first"].NeedsAttention || full["dlg-first"].Descriptor.Task != events[0].Created.Descriptor.Task {
			t.Fatal("lost the last update or the ordinary fold's task")
		}
		if n := len(family["dlg-first"].Descriptor.Task); n != 0 {
			t.Fatalf("family scan retained %d bytes of task payload", n)
		}
		journal, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID)
		want := DelegateFamilyEdge{
			DelegateID: "dlg-last", ChildSessionID: last, TranscriptRef: "local:" + last,
			OwnerSessionID: rootID, ParentDelegateID: "dlg-first", VisibleSessionID: rootID, ACPHarness: "fixture",
		}
		if err != nil || journal.Torn || len(journal.Edges) != 2 || journal.Edges[0] != want && journal.Edges[1] != want {
			t.Fatalf("late creation: %+v, %v", journal, err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, int64(len(raw)-1)); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID); err != nil || !got.Torn || len(got.Edges) != 0 {
			t.Fatalf("uncommitted batch returned %d edges, torn=%t, %v", len(got.Edges), got.Torn, err)
		}
		const overflow = "18446744073709551616"
		for _, edit := range [][2]string{
			{`"task":"test work"`, `"task":""`},
			{`"dlg-last"`, `"dlg-first"`},
			{`"seq":8194`, `"seq":8193`},
			{`"seq":8194`, `"seq":8194,"unknown":true`},
			{`"seq":8194`, `"seq":`},
			{`"seq":8194`, `"seq":` + overflow},
			{"]}\n", "]}{}\n"},
			{"]}\n", "],\"events\":[]}\n"},
		} {
			bad := bytes.Replace(raw, []byte(edit[0]), []byte(edit[1]), 1)
			if err := os.WriteFile(path, bad, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := delegatestore.ReadEvents(path); err == nil {
				t.Fatalf("ordinary reader accepted mutation %q", edit)
			}
			got, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID)
			if err == nil || len(got.Edges) != 0 {
				t.Fatalf("late corruption returned %d edges, %v", len(got.Edges), err)
			}
			// Format the decoder's own error after the wide batch is released.
			switch edit[1] {
			case `"seq":`:
				cause, ok := errors.AsType[*json.SyntaxError](err)
				if !ok || cause.Offset <= 64<<10 {
					t.Fatalf("missing late syntax error: %v", err)
				}
				t.Logf("syntax: %v", cause)
			case `"seq":` + overflow:
				cause, ok := errors.AsType[*json.UnmarshalTypeError](err)
				if !ok || !strings.Contains(cause.Value, overflow) {
					t.Fatalf("missing rejected sequence: %v", err)
				}
				t.Logf("overflow: %v", cause)
			}
		}
	})

	t.Run("payload validation matches ordinary fold", func(t *testing.T) {
		stateDir := t.TempDir()
		root, child := identifier.MustNewSessionID(), identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(stateDir, root)
		appendDelegateFamilyTestEvents(t, path, make(delegatestore.State),
			delegateFamilyTestAdmission("digest"), delegateFamilyTestCreated("dlg-child", child, root, "fixture"),
			delegatestore.Event{Kind: delegatestore.EventDelegateRunStarted, DelegateID: "dlg-child",
				RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: time.Unix(1, 0)}},
			delegatestore.Event{Kind: delegatestore.EventDelegateUpdatePosted, DelegateID: "dlg-child",
				UpdatePosted: &delegatestore.UpdatePosted{Generation: 1, Message: "update"}},
			delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: "dlg-child",
				TerminalPrepared: &delegatestore.TerminalPrepared{Generation: 1, Packet: delegatestore.TerminalPacket{
					Kind: delegatestore.PacketReported, Message: json.RawMessage(`"terminal"`),
				}}},
			delegatestore.Event{Kind: delegatestore.EventDelegateRunFinished, DelegateID: "dlg-child",
				RunFinished: &delegatestore.RunFinished{Generation: 1, Disposition: delegatestore.DispositionReported, DeliveryID: "dlg-child/delivery/1",
					Outcome: delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, EndedAt: time.Unix(2, 0)}}},
			delegateFamilyTestCreated("dlg-late", identifier.MustNewSessionID(), root, "fixture"))
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, edit := range []struct {
			from, to string
			valid    bool
		}{
			{`"events":`, `"Events":`, true},
			{`"events":`, `"\u0045VENTS":`, true},
			{`"events":`, `"e_vents":`, false},
			{`"task":"test work"`, `"task":"ok","RESULT_SCHEMA":{"type":"object","properties":{}}`, true},
			{`"task":"test work"`, `"task":"ok","result_schema":{"type":}`, false},
			{`"task":"test work"`, `"task":"","TASK":"\u0000","task":null`, true},
			{`"task":"test work"`, `"task":"ok","task":""`, false},
			{`"task":"test work"`, `"task":true`, false},
			{`"task":"test work"`, `"task":"ok","frozen_role_prompt":[]`, false},
			{`"task":"test work"`, `"task":"ok","frozen_role_prompt":"\x00"`, false},
			{`"task":"test work"`, `"task":"ok","frozen-role-prompt":"text"`, false},
			{`"task":"test work"`, `"task":"ok","FROZEN_SKILL_BODIES":["one",null,"\u0000"]`, true},
			{`"task":"test work"`, `"task":"ok","frozen_skill_bodies":"one"`, false},
			{`"task":"test work"`, `"task":"ok","frozen_skill_bodies":["one",false]`, false},
			{`"task":"test work"`, `"task":"ok","frozen_skill_bodies":["one","\x00"]`, false},
			{`"digest":"digest"`, `"digest":"d","Digest":""`, false},
			{`"digest":"digest"`, `"digest":{}`, false},
			{`"message":"update"`, `"message":" \n\t\u000b\f\r\u00a0　"`, false},
			{`"message":"update"`, `"message":"\u2007\u0000","MESSAGE":null`, true},
			{`"message":"update"`, `"message":" \/"`, true},
			{`"message":"update"`, `"message":"x","Message":"\u2003"`, false},
			{`"message":"update"`, `"message":42`, false},
			{`"message":"terminal"`, `"metadata":true`, false},
			{`"message":"terminal"`, `"message":null,"metadata":{"data":[1,2]}`, true},
			{`"message":"terminal"`, `"message":null,"metadata":{"data":}`, false},
			{`"message":"terminal"`, `"message":null,"Warnings":["one",null],"structured_result":{}`, true},
			{`"message":"terminal"`, `"message":null,"warnings":["one",false]`, false},
			{`"message":"terminal"`, `"message":null,"structured_result":"` + strings.Repeat("s", delegatestore.MaxTerminalStructuredResultBytes) + `","STRUCTURED_RESULT":null`, true},
			{`"message":"terminal"`, `"message":null,"structured_result":"` + strings.Repeat("s", delegatestore.MaxTerminalStructuredResultBytes) + `"`, false},
			{`"kind":"reported"`, `"kind":"update"`, false},
			{`"delivery_id":"dlg-child/delivery/1"`, `"delivery_id":"dlg-child/delivery/1","packet":{"kind":"reported","message":{"x":1}}`, true},
			{`"delivery_id":"dlg-child/delivery/1"`, `"delivery_id":"dlg-child/delivery/1","packet":{"kind":"reported"}`, false},
		} {
			if !bytes.Contains(raw, []byte(edit.from)) {
				t.Fatalf("missing mutation target %q", edit.from)
			}
			if err := os.WriteFile(path, bytes.Replace(raw, []byte(edit.from), []byte(edit.to), 1), 0o600); err != nil {
				t.Fatal(err)
			}
			_, ordinaryErr := delegatestore.ReadEvents(path)
			journal, err := ReadDelegateFamilyJournal(t.Context(), stateDir, root)
			wantEdges := 0
			if edit.valid {
				wantEdges = 2
			}
			if (ordinaryErr == nil) != edit.valid || (err == nil) != edit.valid || len(journal.Edges) != wantEdges {
				t.Fatalf("%.120s: ordinary=%v, family=%+v, %v", edit.to, ordinaryErr, journal, err)
			}
		}
	})

	t.Run("large delegate family", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(stateDir, rootID)
		events := make([]delegatestore.Event, 8193)
		for i := range events {
			events[i] = delegateFamilyTestCreated(identifier.MustNewSessionID(), identifier.MustNewSessionID(), rootID, "fixture")
		}
		appendDelegateFamilyTestEvents(t, path, make(delegatestore.State), events...)
		got, err := ReadDelegateFamilyJournal(t.Context(), stateDir, rootID)
		if err != nil || got.Torn || len(got.Edges) != len(events) {
			t.Fatalf("large family returned %d edges, %v", len(got.Edges), err)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		path := schema.SessionDelegateJournalPath(stateDir, rootID)
		appendDelegateFamilyTestEvents(t, path, make(delegatestore.State),
			delegateFamilyTestCreated("dlg-child", identifier.MustNewSessionID(), rootID, "fixture"))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := ReadDelegateFamilyJournal(ctx, stateDir, rootID); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled read error = %v", err)
		}
	})
}

// Serial: TotalAlloc measures the whole process. Closing a chain must not
// allocate a new set of descendant projections for each ancestor.
func TestReadDelegateFamilyJournalClosures(t *testing.T) {
	const depth = 64
	stateDir, root := t.TempDir(), identifier.MustNewSessionID()
	path := schema.SessionDelegateJournalPath(stateDir, root)
	events := make([]delegatestore.Event, 2*depth)
	parent, owner := "", root
	for i := range depth {
		child := identifier.MustNewSessionID()
		id := "dlg-" + child
		events[i] = delegateFamilyTestCreated(id, child, owner, "fixture")
		events[i].Created.Descriptor.ParentDelegateID = parent
		events[depth+i] = delegatestore.Event{
			Kind: delegatestore.EventDelegateResumabilityClosed, DelegateID: id,
			ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "working_dir_missing"},
		}
		parent, owner = id, child
	}
	full := appendDelegateFamilyTestEvents(t, path, make(delegatestore.State), events...)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	journal, err := ReadDelegateFamilyJournal(t.Context(), stateDir, root)
	runtime.ReadMemStats(&after)
	if err != nil || journal.Torn || len(journal.Edges) != depth {
		t.Fatalf("nested closures: %d edges, torn=%t, %v", len(journal.Edges), journal.Torn, err)
	}
	for _, edge := range journal.Edges {
		a := full[edge.DelegateID]
		if a == nil || a.Resumable || edge.ChildSessionID != a.Descriptor.ChildSessionID || edge.ParentDelegateID != a.Descriptor.ParentDelegateID {
			t.Fatalf("unexpected relationship after closure: %+v", edge)
		}
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Errorf("family read allocated %d bytes for %d closed delegates", allocated, depth)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(raw, []byte(`"working_dir_missing"`), []byte(`""`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := delegatestore.ReadEvents(path); err == nil {
		t.Fatal("ordinary reader accepted invalid closure")
	}
	if got, err := ReadDelegateFamilyJournal(t.Context(), stateDir, root); err == nil || len(got.Edges) != 0 {
		t.Fatalf("invalid closure returned %d edges, %v", len(got.Edges), err)
	}
}

// Serial: TotalAlloc measures the whole process. Allow 1 MiB of heap overhead,
// but no heap copy of the wide line or any of its large strings. The
// installed worker test measures peak RSS including the line itself.
func TestReadDelegateFamilyJournalPayloadBudget(t *testing.T) {
	stateDir := t.TempDir()
	root, child := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	payload := strings.Repeat("x", (6<<20)/5)
	created := delegateFamilyTestCreated("dlg-child", child, root, "fixture")
	created.Created.Descriptor.Task = payload
	created.Created.Descriptor.FrozenRolePrompt = payload
	created.Created.Descriptor.FrozenSkillBodies = []string{payload, payload}
	message := json.RawMessage(`"` + payload + `"`)
	full := appendDelegateFamilyTestEvents(t, schema.SessionDelegateJournalPath(stateDir, root), make(delegatestore.State),
		delegateFamilyTestAdmission(payload), created,
		delegatestore.Event{Kind: delegatestore.EventDelegateRunStarted, DelegateID: created.DelegateID,
			RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: time.Unix(1, 0)}},
		delegatestore.Event{Kind: delegatestore.EventDelegateUpdatePosted, DelegateID: created.DelegateID,
			UpdatePosted: &delegatestore.UpdatePosted{Generation: 1, Message: payload}},
		delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: created.DelegateID,
			TerminalPrepared: &delegatestore.TerminalPrepared{Generation: 1, Packet: delegatestore.TerminalPacket{
				Kind: delegatestore.PacketReported, Message: message, Metadata: message,
			}}})
	a := full[created.DelegateID]
	if len(a.PendingDeliveries) != 1 || !bytes.Equal(a.PendingDeliveries[0].Packet.Message, message) ||
		a.PreparedTerminal == nil || !bytes.Equal(a.PreparedTerminal.Message, message) || !bytes.Equal(a.PreparedTerminal.Metadata, message) {
		t.Fatal("ordinary fold lost delivery contents")
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	journal, err := ReadDelegateFamilyJournal(t.Context(), stateDir, root)
	runtime.ReadMemStats(&after)
	if err != nil || journal.Torn || len(journal.Edges) != 1 || journal.Edges[0].ChildSessionID != child {
		t.Fatalf("wide journal: %+v, %v", journal, err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("family read allocated %d bytes for %d bytes of payload", allocated, 8*len(payload))
	}
}
