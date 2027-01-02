package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/atif"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/fuzz/reflectfill"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testperm"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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

// delegateCreateBody marshals a stable-delegate create result via the REAL
// production marshaler (marshalDelegateCreateResult), so these fixtures
// carry exactly the wire shape delegateCreateTool emits — the shape that
// exposed the issue #194 regression (an allowlist-unknown key like
// child_session_id silently downgraded the render to a raw JSON dump).
func delegateCreateBody(t *testing.T, out delegateCreateResult) string {
	t.Helper()
	body, err := marshalDelegateCreateResult(out, 0)
	if err != nil {
		t.Fatalf("marshalDelegateCreateResult: %v", err)
	}
	return body
}

// renderToolCardForResult builds a one-round transcript (assistant call + paired
// result), renders it, and returns the markdown. It is the shared fixture for the
// result-body rendering tests: a single tool call named toolName whose result
// body is the given content string.
func renderToolCardForResult(t *testing.T, toolName, callID string, content any) string {
	t.Helper()
	entries := []transcript.Entry{
		toolCallEntry(call(callID, toolName, `{}`)),
		toolResultEntry(result(callID, toolName, content, false)),
	}
	return renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})
}

// delegateSendToolResult marshals res via the REAL delegate_send marshaler
// (marshalDelegateSendResult) and shapes a ToolResultData exactly like
// production: ToolState carries the JSON state
// (agent/internal/tool/registry.go's StateResult handling — json.Marshal(State)
// — is what session_tool_round.go actually persists), Content carries the
// LLM-facing footer text. toolResultStateOrContent (agent/internal/transcriptview/job.go)
// prefers ToolState, so this is the shape the renderers actually see.
func delegateSendToolResult(t *testing.T, callID string, res sendMessageResult, maxChars int) *llm.ToolResultData {
	t.Helper()
	value, err := marshalDelegateSendResult(res, maxChars)
	if err != nil {
		t.Fatalf("marshalDelegateSendResult: %v", err)
	}
	sr, ok := value.(tool.StateResult)
	if !ok {
		t.Fatalf("marshalDelegateSendResult returned %T, want tool.StateResult", value)
	}
	state, err := json.Marshal(sr.State)
	if err != nil {
		t.Fatalf("marshal delegate_send state: %v", err)
	}
	r := result(callID, "delegate_send", sr.Output, false)
	r.ToolState = state
	return r
}

// assertKnownDelegateShapeRenders proves every field a live delegate marshaler
// emits stays on the condensed job-result status line instead of degrading to
// the raw JSON fallback.
func assertKnownDelegateShapeRenders(t *testing.T, toolName, wire, label string) {
	t.Helper()
	out := renderToolCardForResult(t, toolName, "call_check", wire)
	if !strings.Contains(out, "job_id=") || !strings.Contains(out, "status=") {
		t.Fatalf("%s: condensed status line missing, got:\n%s", label, out)
	}
	if strings.Contains(out, `"delegate_id":`) {
		t.Fatalf("%s: unknown key degraded the status line to a raw JSON dump:\n%s", label, out)
	}
}

// TestRenderMarkdown_DelegateToolCallAppears verifies that a delegate tool call
// and its paired result render in the session transcript markdown, so spawned
// subagents stay auditable in the parent transcript (issue #194). Critically,
// the result must render as the condensed status line, NOT a raw pretty-printed
// JSON dump — the actual regression: an unknown top-level key (child_session_id)
// used to make the transcriptview job-result formatter bail to prettyJSON.
func TestRenderMarkdown_DelegateToolCallAppears(t *testing.T) {
	t.Parallel()
	childRef := "local:01CHILDSESS000000000"
	body := delegateCreateBody(t, delegateCreateResult{
		DelegateID:     "dlg_01",
		ChildSessionID: "sess_01",
		Type:           "delegate",
		Status:         "running",
		TranscriptRef:  childRef,
	})
	entries := []transcript.Entry{
		// seq 0: assistant turn issuing a delegate call.
		toolCallEntry(call("call_delegate", "delegate", `{"prompt":"investigate the render path","agent_type":"explorer"}`)),
		// seq 1: the paired delegate result.
		toolResultEntry(result("call_delegate", "delegate", body, false)),
	}
	out := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})

	// The delegate tool call must appear as a tool card, not be dropped.
	if !strings.Contains(out, "[ok] `delegate`") {
		t.Errorf("expected [ok] delegate card, got:\n%s", out)
	}
	// The delegate's task argument must surface in the input summary so a reader
	// can audit what the subagent was asked to do.
	if !strings.Contains(out, "investigate the render path") {
		t.Errorf("delegate task argument missing from rendered card, got:\n%s", out)
	}
	// The condensed status line: job identity (via the delegate_id fallback),
	// status, and the child transcript_ref so the parent can pivot to the child
	// session.
	if !strings.Contains(out, "job_id=dlg_01") {
		t.Errorf("expected condensed job_id=dlg_01 (delegate_id fallback), got:\n%s", out)
	}
	if !strings.Contains(out, "status=running") {
		t.Errorf("expected condensed status=running, got:\n%s", out)
	}
	if !strings.Contains(out, "transcript_ref="+childRef) {
		t.Errorf("expected condensed transcript_ref=%s, got:\n%s", childRef, out)
	}
	// The delegate call must render under the assistant heading, not as an
	// orphaned "call not shown" result.
	if strings.Contains(out, "Tool results without a shown call") {
		t.Errorf("paired delegate result must not appear as call-not-shown, got:\n%s", out)
	}
	// NOT a raw JSON dump: the pretty-printed "key": value signature (unique to
	// prettyJSON's fallback) must be absent from the condensed rendering.
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderMarkdown_BatchedDelegateToolCallsAppear is the batched sibling of
// TestRenderMarkdown_DelegateToolCallAppears: several delegate calls issued in
// one assistant turn (issue #194's original repro shape) must each render as
// their own condensed status line, not a raw JSON dump.
func TestRenderMarkdown_BatchedDelegateToolCallsAppear(t *testing.T) {
	t.Parallel()
	type spec struct {
		callID, delegateID, childRef string
	}
	specs := []spec{
		{"call_delegate_0", "dlg_batch_0", "local:01BATCH0000000000000"},
		{"call_delegate_1", "dlg_batch_1", "local:01BATCH0000000000001"},
		{"call_delegate_2", "dlg_batch_2", "local:01BATCH0000000000002"},
	}

	calls := make([]*llm.ToolCallData, len(specs))
	results := make([]*llm.ToolResultData, len(specs))
	for i, sp := range specs {
		calls[i] = call(sp.callID, "delegate", fmt.Sprintf(`{"prompt":"batched research task %d"}`, i))
		body := delegateCreateBody(t, delegateCreateResult{
			DelegateID:    sp.delegateID,
			Type:          "delegate",
			Status:        "running",
			TranscriptRef: sp.childRef,
		})
		results[i] = result(sp.callID, "delegate", body, false)
	}
	entries := []transcript.Entry{
		toolCallEntry(calls...),
		toolResultEntry(results...),
	}
	out := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})

	if got := strings.Count(out, "[ok] `delegate`"); got != len(specs) {
		t.Errorf("expected %d [ok] delegate cards, got %d:\n%s", len(specs), got, out)
	}
	for i, sp := range specs {
		if !strings.Contains(out, fmt.Sprintf("batched research task %d", i)) {
			t.Errorf("call %d: task argument missing, got:\n%s", i, out)
		}
		if !strings.Contains(out, "job_id="+sp.delegateID) {
			t.Errorf("call %d: expected condensed job_id=%s, got:\n%s", i, sp.delegateID, out)
		}
		if !strings.Contains(out, "transcript_ref="+sp.childRef) {
			t.Errorf("call %d: expected condensed transcript_ref=%s, got:\n%s", i, sp.childRef, out)
		}
	}
	// NOT a raw JSON dump for any of the batched results.
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("a batched delegate result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderOutline_DelegateToolCallAppears verifies the delegate tool call
// surfaces in the outline (turn map) view too, so the audit pivot works in both
// render formats (issue #194).
func TestRenderOutline_DelegateToolCallAppears(t *testing.T) {
	t.Parallel()
	childRef := "local:01OUTLINEDELEGATE00000000"
	body := delegateCreateBody(t, delegateCreateResult{
		DelegateID:    "dlg_out",
		Type:          "delegate",
		Status:        "completed",
		TranscriptRef: childRef,
	})
	entries := []transcript.Entry{
		toolCallEntry(call("call_del", "delegate", `{"prompt":"map the render path"}`)),
		toolResultEntry(result("call_del", "delegate", body, false)),
	}
	out := renderEntriesPageOutline(t, entries)

	// The outline line must name the delegate tool.
	if !strings.Contains(out, "delegate") {
		t.Errorf("outline missing delegate tool name, got:\n%s", out)
	}
	// The job lifecycle bracket must surface the child transcript_ref so the
	// parent can pivot to the child session.
	wantBracket := "delegate[status=completed child=" + childRef + "]"
	if !strings.Contains(out, wantBracket) {
		t.Errorf("outline missing delegate lifecycle bracket %q, got:\n%s", wantBracket, out)
	}
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("outline must never contain raw JSON, got:\n%s", out)
	}
}

// TestRenderMarkdown_JobDelegateResult is the headline lifecycle case: a
// delegate create result — the real stable-delegate wire shape produced by
// marshalDelegateCreateResult (issue #194) — renders as the condensed
// status line (job identity via the delegate_id fallback, status, and
// transcript_ref), not a raw JSON dump.
func TestRenderMarkdown_JobDelegateResult(t *testing.T) {
	t.Parallel()
	childRef := "local:01CHILDJOB000000000000"
	body := delegateCreateBody(t, delegateCreateResult{
		DelegateID:    "dlg_delegate_1",
		Type:          "delegate",
		Status:        "completed",
		TranscriptRef: childRef,
		Resumable:     new(true),
	})

	out := renderToolCardForResult(t, "delegate", "call_delegate", body)

	// The status line surfaces status and job identity without a legacy success field.
	if !strings.Contains(out, "status=completed") {
		t.Errorf("expected status=completed on the status line, got:\n%s", out)
	}
	// A stable-delegate create result carries no job_id family — the status line
	// must fall back to delegate_id (jobResult.effectiveJobID, session_outline.go).
	if !strings.Contains(out, "job_id=dlg_delegate_1") {
		t.Errorf("expected job_id=dlg_delegate_1 (delegate_id fallback), got:\n%s", out)
	}
	if strings.Contains(out, "success=") {
		t.Errorf("job result must not render legacy success field, got:\n%s", out)
	}
	if !strings.Contains(out, "transcript_ref="+childRef) {
		t.Errorf("expected transcript_ref=%s on the status line, got:\n%s", childRef, out)
	}

	// NOT a raw JSON dump: the issue #194 regression was exactly this — an
	// allowlist-unknown top-level key (e.g. child_session_id, model) made the
	// transcriptview job-result formatter bail to prettyJSON instead of the condensed status line.
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate create result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderMarkdown_DelegateSendResult drives the real delegate_send
// marshaler (marshalDelegateSendResult) so the fixture matches production's
// actual wire shape: sendMessageResult has no job_id family at all (only
// delegate_id), so the status line's job identity depends entirely on the
// delegate_id fallback (agent/internal/transcriptview/job.go effectiveJobID).
func TestRenderMarkdown_DelegateSendResult(t *testing.T) {
	t.Parallel()
	childRef := "local:01DELEGATESEND000000"
	output := "First line of the report.\nSECOND_LINE_NEEDLE summarizing findings.\nThird line with a conclusion."
	res := delegateSendToolResult(t, "call_send", sendMessageResult{
		DelegateID:    "dlg_01J",
		Type:          "delegate",
		Status:        jobstore.StatusCompleted,
		Action:        "started",
		TranscriptRef: childRef,
		Output:        output,
	}, 0)

	entries := []transcript.Entry{
		toolCallEntry(call("call_send", "delegate_send", `{}`)),
		toolResultEntry(res),
	}
	out := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})

	for _, want := range []string{
		"job_id=dlg_01J",
		"status=completed",
		"transcript_ref=" + childRef,
		"action=started",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("delegate_send render missing %q:\n%s", want, out)
		}
	}

	// The transcript_ref precedes the output, and the output de-escapes to real
	// newlines (the pre-#194 pin, replayed against the real marshaler).
	refIdx := strings.Index(out, childRef)
	outputIdx := strings.Index(out, "SECOND_LINE_NEEDLE")
	if refIdx < 0 || outputIdx < 0 || refIdx > outputIdx {
		t.Fatalf("transcript_ref (%d) must appear BEFORE the output body (%d):\n%s", refIdx, outputIdx, out)
	}
	if strings.Contains(out, `\n`) {
		t.Errorf("escaped \\n must not appear (output must be de-escaped), got:\n%s", out)
	}

	// NOT a raw JSON dump: delegate_send's new fields (task, description,
	// agent_type, ...) used to be allowlist-unknown, forcing the same fallback
	// via toolResultStateOrContent.
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate_send result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderOutline_JobLifecycleBrackets drives the real stable-delegate create
// marshaler so the fixture matches production's wire shape (issue #194): no
// job_id family, only delegate_id.
func TestRenderOutline_JobLifecycleBrackets(t *testing.T) {
	t.Parallel()
	childRef := "local:01OUTLINEJOB000000000"
	body := delegateCreateBody(t, delegateCreateResult{
		DelegateID:    "dlg_outline",
		Type:          "delegate",
		Status:        "completed",
		TranscriptRef: childRef,
	})
	entries := []transcript.Entry{
		toolCallEntry(call("call_delegate", "delegate", `{}`)),
		toolResultEntry(result("call_delegate", "delegate", body, false)),
	}

	out := renderEntriesPageOutline(t, entries)

	want := "delegate[status=completed child=" + childRef + "]"
	if !strings.Contains(out, want) {
		t.Fatalf("outline missing job lifecycle bracket %q:\n%s", want, out)
	}
	if strings.Contains(out, "success=") {
		t.Fatalf("outline job bracket must not include legacy success field:\n%s", out)
	}
}

// TestRenderOutline_DelegateSendLifecycleBrackets drives the real
// delegate_send marshaler (marshalDelegateSendResult), via the same
// ToolState-carrying shape production actually emits.
func TestRenderOutline_DelegateSendLifecycleBrackets(t *testing.T) {
	t.Parallel()
	childRef := "local:01OUTLINEDELEGATESEND"
	res := delegateSendToolResult(t, "call_send", sendMessageResult{
		DelegateID:          "dlg_outline",
		Type:                "delegate",
		Status:              jobstore.StatusRunning,
		Action:              "started",
		RunningInBackground: true,
		TranscriptRef:       childRef,
	}, 0)
	entries := []transcript.Entry{
		toolCallEntry(call("call_send", "delegate_send", `{}`)),
		toolResultEntry(res),
	}

	out := renderEntriesPageOutline(t, entries)

	want := "delegate_send[status=running child=" + childRef + "]"
	if !strings.Contains(out, want) {
		t.Fatalf("outline missing delegate_send lifecycle bracket %q:\n%s", want, out)
	}
}

// TestJobResultKnownKeysCoversLiveDelegateShapes is the schema-drift guard
// (issue #194 RCA fix plan item 3): it walks the REAL marshaled output of the
// two live result marshalers that feed the transcriptview job-result formatter/extractJobResult —
// marshalDelegateCreateResult (the "delegate" create tool) and
// marshalDelegateSendResult (the "delegate_send" tool, via the same
// tool.StateResult path session_tool_round.go actually persists) — and asserts
// every top-level key either marshaler ever emits is present in
// jobResultKnownKeys. reflectfill.Fill (fuzz/reflectfill)
// sets every field to a non-zero value via reflection, so a field added to
// either struct tomorrow is populated and checked with no edit to this test —
// the next drift fails CI, named, instead of silently degrading rendering to a
// raw JSON dump.
func TestJobResultKnownKeysCoversLiveDelegateShapes(t *testing.T) {
	t.Parallel()

	t.Run("delegateCreateResult via marshalDelegateCreateResult", func(t *testing.T) {
		var out delegateCreateResult
		reflectfill.Fill(t, reflect.ValueOf(&out).Elem(), "delegateCreateResult")
		// maxChars<=0 is unbounded (marshalBoundedJSON), so the fit-downgrade
		// path never drops a field out of the fully-populated fixture.
		wire := delegateCreateBody(t, out)
		assertKnownDelegateShapeRenders(t, "delegate", wire, "delegateCreateResult")
	})

	t.Run("delegate_send result via marshalDelegateSendResult", func(t *testing.T) {
		var res sendMessageResult
		reflectfill.Fill(t, reflect.ValueOf(&res).Elem(), "sendMessageResult")
		// delegateSendToolResult marshals via the real delegate_send marshaler
		// and json.Marshal(State) is exactly what agent/internal/tool/registry.go
		// persists into ToolResultData.ToolState (the wire toolResultStateOrContent
		// hands to the transcriptview job-result formatter).
		wire := string(delegateSendToolResult(t, "call_check", res, 0).ToolState)
		assertKnownDelegateShapeRenders(t, "delegate_send", wire, "delegate_send result")
	})
}

// TestJobResultToolsSurviveTranscriptProjections uses both production delegate
// marshalers and drives the renderer modes used by a condensed read, an exact
// expansion, and a bounded continuation preview. The capability list is
// machine data, so assert its field name and enum values rather than surrounding
// prose.
func TestJobResultToolsSurviveTranscriptProjections(t *testing.T) {
	t.Parallel()

	createWire := delegateCreateBody(t, delegateCreateResult{
		DelegateID:    "dlg_tools_create",
		Type:          "delegate",
		Status:        "completed",
		Tools:         []string{"shell", "read_file"},
		TranscriptRef: "local:tools-create",
	})

	sendResult := delegateSendToolResult(t, "call_tools_send", sendMessageResult{
		DelegateID:    "dlg_tools_send",
		Type:          "delegate",
		Status:        jobstore.StatusCompleted,
		Action:        "completed",
		Tools:         []string{"shell", "read_file"},
		TranscriptRef: "local:tools-send",
	}, 0)
	sendWire := string(sendResult.ToolState)

	for _, tc := range []struct {
		name   string
		tool   string
		callID string
		wire   string
	}{
		{name: "create", tool: "delegate", callID: "call_tools_create", wire: createWire},
		{name: "send", tool: "delegate_send", callID: "call_tools_send", wire: sendWire},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, projection := range []struct {
				name string
				opts transcriptview.MarkdownOptions
			}{
				{name: "condensed", opts: transcriptview.MarkdownOptions{}},
				{name: "expansion", opts: transcriptview.MarkdownOptions{ExpandTurn: new(0)}},
				{name: "continuation", opts: transcriptview.MarkdownOptions{ExpandTurn: new(0), OffsetBytes: 1, MaxBytes: 1}},
			} {
				t.Run(projection.name, func(t *testing.T) {
					entries := []transcript.Entry{
						toolCallEntry(call(tc.callID, tc.tool, `{}`)),
						toolResultEntry(result(tc.callID, tc.tool, tc.wire, false)),
					}
					out := renderEntriesPageMarkdown(t, entries, projection.opts)
					if !strings.Contains(out, "tools=[shell,read_file]") {
						t.Fatalf("%s projection dropped capability tools:\n%s", projection.name, out)
					}
				})
			}
		})
	}
}

// TestRenderMarkdown_DelegateCreateErrorSurfaces guards against a narrower
// version of the issue #194 regression: once "error" is added to
// jobResultKnownKeys so a failed-but-identified delegate create no longer dumps
// raw JSON, the StartError text itself must still be visible in the condensed
// rendering (via jobResultMetadataKeys) — not silently dropped now that the
// dump-with-full-evidence fallback no longer fires for it.
func TestRenderMarkdown_DelegateCreateErrorSurfaces(t *testing.T) {
	t.Parallel()
	body := delegateCreateBody(t, delegateCreateResult{
		DelegateID: "dlg_partial_fail",
		Type:       "delegate",
		Status:     "failed",
		StartError: "sandbox denied: escalation beyond parent floor",
	})

	out := renderToolCardForResult(t, "delegate", "call_delegate", body)

	if !strings.Contains(out, "sandbox denied: escalation beyond parent floor") {
		t.Errorf("StartError must remain visible in the condensed rendering, got:\n%s", out)
	}
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate create result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderMarkdown_DelegateCreateArtifactsDirSurfaces pins that the artifacts
// directory stays visible in the condensed status line instead of becoming a
// known-but-invisible key the moment the raw-JSON fallback stops firing.
func TestRenderMarkdown_DelegateCreateArtifactsDirSurfaces(t *testing.T) {
	t.Parallel()
	body := delegateCreateBody(t, delegateCreateResult{
		DelegateID:   "dlg_artifacts",
		Type:         "delegate",
		Status:       "created",
		ArtifactsDir: "/state/sessions/sess_child/artifacts",
	})

	out := renderToolCardForResult(t, "delegate", "call_artifacts", body)

	if !strings.Contains(out, "artifacts_dir=/state/sessions/sess_child/artifacts") {
		t.Errorf("artifacts_dir must stay visible in the condensed rendering, got:\n%s", out)
	}
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("delegate create result rendered as a raw JSON dump instead of the condensed status line, got:\n%s", out)
	}
}

// TestRenderOutline_BatchedDelegateToolCallsAppear is the batched sibling of
// TestRenderOutline_DelegateToolCallAppears: each delegate call in a batched
// round gets its own lifecycle bracket.
func TestRenderOutline_BatchedDelegateToolCallsAppear(t *testing.T) {
	t.Parallel()
	type spec struct {
		callID, delegateID, childRef, status string
	}
	specs := []spec{
		{"call_delegate_0", "dlg_out_0", "local:01OUTBATCH000000000000", "running"},
		{"call_delegate_1", "dlg_out_1", "local:01OUTBATCH000000000001", "completed"},
		{"call_delegate_2", "dlg_out_2", "local:01OUTBATCH000000000002", "running"},
	}

	calls := make([]*llm.ToolCallData, len(specs))
	results := make([]*llm.ToolResultData, len(specs))
	for i, sp := range specs {
		calls[i] = call(sp.callID, "delegate", fmt.Sprintf(`{"prompt":"outline batch task %d"}`, i))
		body := delegateCreateBody(t, delegateCreateResult{
			DelegateID:    sp.delegateID,
			Type:          "delegate",
			Status:        sp.status,
			TranscriptRef: sp.childRef,
		})
		results[i] = result(sp.callID, "delegate", body, false)
	}
	entries := []transcript.Entry{
		toolCallEntry(calls...),
		toolResultEntry(results...),
	}
	out := renderEntriesPageOutline(t, entries)

	for _, sp := range specs {
		want := "delegate[status=" + sp.status + " child=" + sp.childRef + "]"
		if !strings.Contains(out, want) {
			t.Errorf("outline missing bracket %q, got:\n%s", want, out)
		}
	}
	if strings.Contains(out, `"delegate_id":`) {
		t.Errorf("outline must never contain raw JSON, got:\n%s", out)
	}
}

// startTestShellJob creates a running shell job and finalizes it at cleanup.
func startTestShellJob(t *testing.T, jm *jobManager, command string) *jobstore.JobRecord {
	t.Helper()
	rec, err := jm.createShell(createShellOpts{Command: command})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	return rec
}

// readShellJobTranscript appends output to a running shell job and reads its
// transcript through the session's read_transcript tool.
func readShellJobTranscript(t *testing.T, s *Session, rec *jobstore.JobRecord, output []byte) transcriptview.MarkdownEnvelope {
	t.Helper()
	run := runningJobByID(t, s.jobManager, rec.JobID)
	if _, err := s.jobManager.appendJobOutput(rec.JobID, run.Output, output); err != nil {
		t.Fatalf("appendJobOutput: %v", err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "read",
		Name:      "read_transcript",
		Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":"job:%s"}`, rec.JobID)),
	})
	if res.IsError {
		t.Fatalf("read_transcript returned error: %s", res.Output)
	}
	var out transcriptview.MarkdownEnvelope
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, res.Output)
	}
	return out
}

func TestReadTranscriptReadsShellJobRef(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rec := startTestShellJob(t, s.jobManager, "printf hello")
	out := readShellJobTranscript(t, s, rec, []byte("hello\n"))
	if out.TranscriptRef != "job:"+rec.JobID {
		t.Fatalf("transcript_ref = %q, want job:%s", out.TranscriptRef, rec.JobID)
	}
	if out.ContentType != "text/markdown" {
		t.Fatalf("content_type = %q, want text/markdown", out.ContentType)
	}
	if !strings.Contains(out.Content, "hello") {
		t.Fatalf("content missing shell output: %q", out.Content)
	}
	if !strings.Contains(out.Content, "total_bytes: 6") {
		t.Fatalf("content missing retained byte count: %q", out.Content)
	}
	if strings.Contains(out.Content, "dropped_bytes:") {
		t.Fatalf("complete output should not report dropped bytes: %q", out.Content)
	}
}

// TestReadTranscriptReadsUnpersistedShellJobRef covers a job owned by a
// session with no state dir. Its store lives under the process's unpersisted
// state root, and the read bounds its symlink refusal at that root, so a temp
// dir reached through a symlink (macOS's /var -> /private/var) does not refuse
// the read.
func TestReadTranscriptReadsUnpersistedShellJobRef(t *testing.T) {
	s := newTestSession(t)
	rec := startTestShellJob(t, s.jobManager, "printf hello")

	// Assert the session is unpersisted, so the test cannot silently start
	// covering the state-dir path.
	if got := s.StateDir(); got != "" {
		t.Fatalf("session state dir = %q, want empty so the job store uses the unpersisted root", got)
	}
	owner, err := identifier.JobOwnerSessionID(rec.JobID)
	if err != nil {
		t.Fatalf("JobOwnerSessionID: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(schema.SessionWorkDir("", owner), "jobs.jsonl")); statErr != nil {
		t.Fatalf("job journal is not under the unpersisted state root: %v", statErr)
	}

	out := readShellJobTranscript(t, s, rec, []byte("hello\n"))
	if !strings.Contains(out.Content, "hello") {
		t.Fatalf("content missing shell output: %q", out.Content)
	}
}

func TestReadTranscriptSearchEnvelopeStaysBelowRegistryBackstop(t *testing.T) {
	t.Parallel()
	const maxPatternChars = 65_536
	s := newArtifactTestRoot(t)
	ref, err := s.artifactStore.Put([]byte("short retained line\n"))
	if err != nil {
		t.Fatalf("put artifact: %v", err)
	}
	pattern := strings.Repeat("<", maxPatternChars) // Go's JSON encoder expands each rune to \\u003c.
	args, err := json.Marshal(map[string]any{"transcript_ref": ref, "output_match": pattern})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	result := s.execTool(context.Background(), llm.ToolCallData{
		ID: "large-read-transcript-search", Name: "read_transcript", Type: "function", Arguments: args,
	}, "")
	if result.IsError {
		t.Fatalf("large valid RE2 search failed: %s", result.Output)
	}
	if result.Truncated {
		t.Fatalf("search relied on generic truncation: %#v", result)
	}
	if !json.Valid([]byte(result.Output)) {
		t.Fatalf("search response is not exact JSON: %q", result.Output)
	}
	if got := len([]rune(result.Output)); got >= transcripttool.MaxChars {
		t.Fatalf("serialized search response = %d characters, want < %d", got, transcripttool.MaxChars)
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(result.Output), &envelope); err != nil {
		t.Fatalf("decode exact response: %v", err)
	}
	if envelope["output_match"] != pattern || envelope["transcript_ref"] != ref {
		t.Fatalf("search envelope lost fixed fields: keys=%v", envelope)
	}
}

func TestForeignTranscriptReadDoesNotBroadenJobTools(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	current := jobtest.Bucket(t, stateHome, jobtest.CurrentProject)
	foreign := jobtest.Bucket(t, stateHome, jobtest.SiblingProject)
	caller := newSession(t, withConfig(SessionConfig{StateDir: current, MaxSubagentDepth: 1}))
	foreignOwner := identifier.MustNewSessionID()
	foreignJobID := identifier.MustNewJobID(foreignOwner)
	jobtest.SeedRecord(t, foreign, foreignOwner, foreignJobID, "/untrusted/decoy.log", "FOREIGN_MARKER\n", job.MaxOutputRetentionBytes, false, 0, nil)
	var envelope transcriptview.MarkdownEnvelope
	readBoundTranscript(t, caller.transcriptSources(), map[string]any{"transcript_ref": "job:" + foreignJobID}, &envelope)
	if !strings.Contains(envelope.Content, "FOREIGN_MARKER") || envelope.TranscriptRef != "job:"+foreignJobID {
		t.Fatalf("foreign envelope = %+v", envelope)
	}

	listedValue, err := jobListTool(caller, map[string]any{}, jobToolResultDefaultMaxChar)
	if err != nil {
		t.Fatalf("job_list: %v", err)
	}
	listed := listedValue.(tool.StateResult).State.(jobListResult)
	for _, job := range listed.Items {
		if job.JobID == foreignJobID {
			t.Fatalf("job_list disclosed foreign job %q", foreignJobID)
		}
	}
	if _, err := jobStatusTool(caller, map[string]any{"job_id": foreignJobID}, jobToolResultDefaultMaxChar); !errors.Is(err, jobview.ErrNotFound) {
		t.Fatalf("job_status error = %v, want scoped not found", err)
	}
	if _, err := jobStopTool(context.Background(), caller, map[string]any{"job_id": foreignJobID}, jobToolResultDefaultMaxChar); !errors.Is(err, jobview.ErrNotFound) {
		t.Fatalf("job_stop error = %v, want scoped not found", err)
	}
	if _, err := jobWatchTool(caller, map[string]any{
		"operation": "create", "source": foreignJobID,
		"events": []any{"job.notification"},
	}, jobToolResultDefaultMaxChar); err == nil {
		t.Fatal("job_watch accepted foreign source")
	}
}

// newIdentitySession is a stateful session with a scripted provider: every
// request answers with a terminal communicate.
func newIdentitySession(t *testing.T) *Session {
	t.Helper()
	steps := make([]func(llm.Request) llm.Response, 8)
	for i := range steps {
		steps[i] = func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "done") }
	}
	return newSession(t,
		withSteps(steps...),
		withConfig(SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
}

func TestSessionWritesCarryIdentityAndModel(t *testing.T) {
	s := newIdentitySession(t)
	// A model switch before the first execution of a fresh session is a
	// startup entry: the prelude.
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, s)
	if len(entries) < 3 {
		t.Fatalf("only %d entries", len(entries))
	}
	for i, entry := range entries {
		turn := entry.Turn
		if turn.Format != schema.TurnFormatIdentity || turn.TurnID == "" {
			t.Errorf("entry %d (%s) lacks identity: format %d, turn %q", i, turn.Kind, turn.Format, turn.TurnID)
		}
		if turn.Model == "" {
			t.Errorf("entry %d (%s) has no model", i, turn.Kind)
		}
	}
	first := entries[0].Turn
	if first.Kind != schema.TurnModelSwitch || first.TurnID != appwire.SystemPreludeTurnID || first.TurnKind != schema.TurnSpanPrelude {
		t.Fatalf("first entry = %s in %q (%s), want the prelude's model switch", first.Kind, first.TurnID, first.TurnKind)
	}
}

func TestAttentionDeliveredWhileIdleIsADeliveryTurn(t *testing.T) {
	s := newIdentitySession(t)
	if _, err := s.appendDelegateNotificationDurably("delegate:d1", "the delegate reported"); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, s)
	last := entries[len(entries)-1].Turn
	if last.AttentionID != "delegate:d1" || last.TurnKind != schema.TurnSpanDelivery || !strings.HasPrefix(last.TurnID, "t_") {
		t.Fatalf("attention entry = %+v", last)
	}
}

func TestColdAttentionIsADeliveryTurn(t *testing.T) {
	s := newIdentitySession(t)
	path, id := s.TranscriptPath(), s.ID()
	s.Close()
	if _, err := delivery.AppendColdNotification(path, id, "delegate:cold", "a cold report", time.Now(), transcript.OpenWriterForSession); err != nil {
		t.Fatal(err)
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	last := entries[len(entries)-1].Turn
	if last.AttentionID != "delegate:cold" || last.TurnKind != schema.TurnSpanDelivery || last.Format != schema.TurnFormatIdentity {
		t.Fatalf("cold attention entry = %+v", last)
	}
}

// A resident session's attention resolutions carry its model, like every
// other entry it records.
func TestResidentAttentionResolutionCarriesTheModel(t *testing.T) {
	s := newIdentitySession(t)
	if _, err := s.appendDelegateNotificationDurably("delegate:d1", "the delegate reported"); err != nil {
		t.Fatal(err)
	}
	if err := s.resolveAttentionDurably([]string{"delegate:d1"}, attentionfold.Consumed); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, s)
	last := entries[len(entries)-1].Turn
	if last.Kind != schema.TurnAttentionResolution || last.Model == "" {
		t.Fatalf("resolution = %s with model %q", last.Kind, last.Model)
	}
}

// A client mutation ID can survive a copy in any of the transcript's identity fields.
func TestHighestClientMutationTurnSequence(t *testing.T) {
	turns := []schema.Turn{
		{TurnID: "turn_m2"}, {StableTurnID: "turn_m5"}, {OwningTurnID: "turn_m3"},
		{TurnID: "t_abc"}, {StableTurnID: "turn_11"}, {StableTurnID: "q_1"},
	}
	for _, tc := range []struct {
		copy schema.Turn
		want uint64
	}{
		{schema.Turn{}, 5},
		{schema.Turn{TurnID: "turn_m8"}, 8},
		{schema.Turn{OwningTurnID: "turn_m9"}, 9},
	} {
		entries := transcripttest.Entries(append(turns, tc.copy))
		if got := highestClientMutationTurnSequence(slices.All(entries)); got != tc.want {
			t.Errorf("highest = %d, want %d", got, tc.want)
		}
	}
}

func TestTranscriptRef_RoundTripLocal(t *testing.T) {
	t.Parallel()
	ref := bucketref.RefFor("", "01JABC")
	if ref != "local:01JABC" {
		t.Fatalf("got %q", ref)
	}
	bucket, id, err := transcriptsearch.DecodeRef(ref)
	if err != nil || bucket != "" || id != "01JABC" {
		t.Fatalf("bucket=%q id=%q err=%v", bucket, id, err)
	}
}

func TestTranscriptRef_RoundTripCrossBucket(t *testing.T) {
	t.Parallel()
	ref := bucketref.RefFor("myproj-a1b2c3d4e5", "01JABC")
	if ref != "proj:myproj-a1b2c3d4e5:01JABC" {
		t.Fatalf("got %q", ref)
	}
	bucket, id, err := transcriptsearch.DecodeRef(ref)
	if err != nil || bucket != "myproj-a1b2c3d4e5" || id != "01JABC" {
		t.Fatalf("ref=%q bucket=%q id=%q err=%v", ref, bucket, id, err)
	}
	bucket, id, err = transcriptsearch.DecodeRef("proj:a1b2c3d4e5f60718:01JABC")
	if err != nil || bucket != "a1b2c3d4e5f60718" || id != "01JABC" {
		t.Fatalf("legacy ref bucket=%q id=%q err=%v", bucket, id, err)
	}
}

func TestConversationSignalsIgnoreTranscriptOnlyEntries(t *testing.T) {
	plain := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("u")), schema.NewTurn(schema.TurnAssistant, llm.Assistant("a"))}
	want, _ := (&Session{history: plain}).conversationSignals()
	if got, _ := (&Session{history: schematest.InterleaveTranscriptOnly(plain)}).conversationSignals(); got != want {
		t.Fatalf("history turns = %d, want %d", got, want)
	}
}

func TestExpandHistoryPassesOverTranscriptOnlyEntries(t *testing.T) {
	plain := ResumeHistory(transcripttest.Entries(schematest.TurnsWithOrphanedCall()))
	want := replay.Expand(plain, replay.Scope{})
	if got := replay.Expand(schematest.InterleaveTranscriptOnly(plain), replay.Scope{}); !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("wire messages differ:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

// communicate records its message before it announces it: when the event
// reaches a consumer, the entry is already in the file, in the running
// execution and before the round's tool results.
func TestCommunicateIsRecordedBeforeItIsAnnounced(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(respond(agenttest.ToolCallResponse(communicateCallArgs("comm-1", map[string]any{"content": "halfway", "next": "send_and_continue"}))))
	var mu sync.Mutex
	recordedAtEmit := map[string]bool{}
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind != events.EventCommunicate {
			return
		}
		data := ev.Data.(events.CommunicateData)
		found := false
		for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate) {
			found = found || turn.Communicate.CallID == data.CallID
		}
		mu.Lock()
		recordedAtEmit[data.CallID] = found
		mu.Unlock()
	}, func() { close(drained) })
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	<-drained
	mu.Lock()
	defer mu.Unlock()
	if len(recordedAtEmit) != 2 || !recordedAtEmit["comm-1"] || !recordedAtEmit["communicate_test_call"] {
		t.Fatalf("communicate events and whether their entry was recorded first: %v", recordedAtEmit)
	}
	turns := transcriptTurnsOf(t, s)
	communicates := entriesOfKind(turns, schema.TurnCommunicate)
	first := communicates[0]
	if first.Communicate.Message != "halfway" || first.Communicate.EndTurn || first.TurnKind != "" {
		t.Fatalf("first communicate entry = %+v", first)
	}
	for i, turn := range turns {
		if turn.Kind == schema.TurnCommunicate && turn.Communicate.CallID == "comm-1" {
			if next := turns[i+1]; next.Kind != schema.TurnToolResults || next.TurnID != turn.TurnID {
				t.Fatalf("the communicate entry is followed by %s in %q, want its round's tool results", next.Kind, next.TurnID)
			}
		}
	}
}

// A communicate call that fails validation delivers nothing and records
// nothing.
func TestAFailedCommunicateRecordsNothing(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(respond(agenttest.ToolCallResponse(communicateCallArgs("comm-empty", map[string]any{"content": ""}))))
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	communicates := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate)
	if len(communicates) != 1 || communicates[0].Communicate.CallID == "comm-empty" {
		t.Fatalf("communicate entries = %+v, want only the later delivered one", communicates)
	}
}

// A session with no state directory delivers communicate exactly as before.
func TestCommunicateWithoutATranscriptStillDelivers(t *testing.T) {
	s := newSession(t, withSteps(func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "done") }))
	events := drainEvents(s)
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	delivered := 0
	for _, ev := range events() {
		if ev.Kind == "COMMUNICATE" {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("%d communicate events, want 1", delivered)
	}
}

// A communicate delivery whose entry a poisoned writer refuses to record is
// still announced for a session nobody serves: unserved sessions keep
// today's warn-and-continue (Task 27), so a served daemon consumer -- not a
// direct call through deliverCommunicate -- is what would fail closed instead
// (TestAnUnrecordedCommunicateFailsAServedSessionClosed,
// TestAPoisonedWriterFailsAServedSessionClosed). deliverCommunicate is
// exercised directly, past the tool call layer, so the fault lands exactly on
// its own write rather than an earlier one in the turn's admission.
func TestCommunicateNotRecordedByAPoisonedWriterStillAnnouncesWhenUnserved(t *testing.T) {
	s, _ := newExecutionSession(t)
	// COMMUNICATE goes through the synced door, which attempts a rollback on a
	// partial write; only a rollback that also fails leaves the writer
	// poisoned (attachEnvironmentPoisoningWrite), unlike the buffered door's
	// plain partial write (armEnvironmentPartialWrite).
	attachEnvironmentPoisoningWrite(t, s, errors.New("injected transcript write failure"), errors.New("injected rollback failure"))
	collectEvents := drainEvents(s)
	if err := s.deliverCommunicate(events.CommunicateData{CallID: "comm-poisoned", EndTurn: true, Message: "lost"}); err != nil {
		t.Fatalf("deliverCommunicate on an unserved session: %v", err)
	}
	if !s.attachedTranscript().Poisoned() {
		t.Fatal("setup: the writer was not poisoned")
	}
	s.Close()
	if got := countKind(collectEvents(), events.EventCommunicate); got != 1 {
		t.Fatalf("%d EventCommunicate for an unserved session's unrecorded message, want 1 (warn-and-continue)", got)
	}
	for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate) {
		t.Fatalf("a COMMUNICATE entry landed despite the poisoned writer: %+v", turn)
	}
}

// The communicate tool call itself succeeds for an unserved session even
// when its entry is not recorded: only a served session fails closed on an
// unrecorded COMMUNICATE (Task 27); an unserved one keeps today's
// warn-and-continue, so the model is told what a client was actually shown.
func TestCommunicateToolSucceedsWhenNotRecordedAndUnserved(t *testing.T) {
	s, _ := newExecutionSession(t)
	attachEnvironmentPoisoningWrite(t, s, errors.New("injected transcript write failure"), errors.New("injected rollback failure"))
	res := s.reg.ExecuteCall(context.Background(), s.env, communicateCallArgs("comm-poisoned", map[string]any{"content": "lost", "next": "send_and_end_turn"}))
	if res.IsError {
		t.Fatalf("communicate call failed on an unserved session despite warn-and-continue: %+v", res)
	}
	if !s.attachedTranscript().Poisoned() {
		t.Fatal("setup: the writer was not poisoned")
	}
}

func TestToolRepairIsRecordedAsANotice(t *testing.T) {
	s, adapter := newExecutionSession(t)
	s.registerTool("widget", "does a thing", widgetSchema(), func(context.Context, any) (any, error) { return "done", nil })
	adapter.Script(respond(agenttest.ToolCallResponse(llm.ToolCallData{ID: "w1", Name: "widget", Arguments: json.RawMessage(`{"path":"/x"}`)})))
	if _, err := s.ProcessInput(context.Background(), "call widget", nil); err != nil {
		t.Fatal(err)
	}
	notices := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnNotice)
	if len(notices) != 1 || notices[0].Notice.Kind != schema.NoticeToolRepair || notices[0].Notice.ToolRepair.CallID != "w1" || len(notices[0].Notice.ToolRepair.Changes) == 0 {
		t.Fatalf("notices = %+v", notices)
	}
}

func TestTurnLimitIsRecordedAsANotice(t *testing.T) {
	s, adapter := newExecutionSession(t)
	s.cfg.MaxToolRoundsPerInput = 1
	s.registerTool("widget", "does a thing", widgetSchema(), func(context.Context, any) (any, error) { return "done", nil })
	adapter.Script(respond(agenttest.ToolCallResponse(llm.ToolCallData{ID: "w1", Name: "widget", Arguments: json.RawMessage(`{"file_path":"/x"}`)})))
	if _, err := s.ProcessInput(context.Background(), "loop", nil); err == nil {
		t.Fatal("the tool-round cap did not end the input")
	}
	notices := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnNotice)
	if len(notices) != 1 || notices[0].Notice.Kind != schema.NoticeTurnLimit || notices[0].Notice.TurnLimit.MaxToolRoundsPerInput != 1 {
		t.Fatalf("notices = %+v", notices)
	}
	for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnFailure) {
		t.Fatalf("a TURN_FAILURE already covers the limit: %+v", turn)
	}
}

func TestTranscriptOnlyWritesNeverEnterHistory(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(respond(agenttest.ToolCallResponse(communicateCallArgs("comm-1", map[string]any{"content": "halfway", "next": "send_and_continue"}))))
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range s.history {
		if turn.Kind.TranscriptOnly() {
			t.Fatalf("%s entered history", turn.Kind)
		}
	}
}

// benchResumeEntries builds the transcript a rerun-heavy session leaves for
// the restore path: reopenMarkers superseded attention rows — a source
// consumed for a start that never presented, and its reopen's fresh copy —
// each followed by the reopen marker that reopens the turn, interleaved with
// the user turns a real conversation carries. The history build and the
// coordinate mappers all read the same slice.
func benchResumeEntries(reopenMarkers int) []transcript.Entry {
	entries := make([]transcript.Entry, 0, reopenMarkers*5+1)
	entries = append(entries, transcript.Entry{Turn: schema.NewTurn(schema.TurnUserInput, llm.User("first"))})
	for i := range reopenMarkers {
		source := fmt.Sprintf("delegate:dlg_bench/delivery/%d", i+1)
		reopened := conversation.ReopenID(source, 2)
		row := func(id string) transcript.Entry {
			turn := schema.NewTurn(schema.TurnSteering, llm.User("the report content"))
			turn.AttentionID = id
			return transcript.Entry{Turn: turn}
		}
		resolution := func(id string) transcript.Entry {
			turn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
			turn.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: id, Disposition: "consumed", ResumeGeneration: 2}
			return transcript.Entry{Turn: turn}
		}
		reopen := func() transcript.Entry {
			turn := schema.NewTurn(schema.TurnReopen, llm.System("x"))
			turn.TurnID = fmt.Sprintf("t_attempt_%d", i+1)
			return transcript.Entry{Turn: turn}
		}
		entries = append(entries,
			row(source),
			resolution(source),
			row(reopened),
			reopen(),
			transcript.Entry{Turn: schema.NewTurn(schema.TurnUserInput, llm.User("work"))},
		)
	}
	return entries
}

// benchResumeCoordinates runs one restore's coordinate pipeline over the
// entries: the history build with its repair insertions, the reopen markers'
// latest-attempt starts, and the fork boundary's divergence map — the three
// reads the resumed-history build and its mappers serve. Every one of them
// reads the same superseded-attention facts, so the transcript folds once
// for all three, not once per position mapped.
func benchResumeCoordinates(entries []transcript.Entry) {
	all := transcript.EntriesOf(entries)
	resumed := conversation.Resume(all, verifiedAttention(all))
	_ = resumed.Divergence(len(entries))
}

func benchResumeCoordinatesOverMarkers(b *testing.B, reopenMarkers int) {
	entries := benchResumeEntries(reopenMarkers)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchResumeCoordinates(entries)
	}
}

func BenchmarkResumeCoordinatesOver16ReopenMarkers(b *testing.B) {
	benchResumeCoordinatesOverMarkers(b, 16)
}

func BenchmarkResumeCoordinatesOver64ReopenMarkers(b *testing.B) {
	benchResumeCoordinatesOverMarkers(b, 64)
}

func TestSession_ExcludesConfiguredCredentialFromResponseEndpointArtifacts(t *testing.T) {
	t.Parallel()
	const credential = "endpoint-path-credential-sentinel"
	const communicateArgs = `{\"content\":\"done\",\"next\":\"send_and_end_turn\",\"output\":{\"message\":\"\",\"data\":{},\"artifacts\":[]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+credential+"/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"stream":true`)) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"id":"chatcmpl-endpoint-material","model":"test-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"communicate-endpoint-material","type":"function","function":{"name":"communicate","arguments":"`+communicateArgs+`"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-endpoint-material",
			"model":"test-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{
				"id":"communicate-endpoint-material",
				"type":"function",
				"function":{"name":"communicate","arguments":"` + communicateArgs + `"}
			}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	t.Cleanup(server.Close)

	// The instance's base URL carries the credential in its path, which is
	// exactly what must not reach a session artifact.
	r := mustTestRegistryOnly(map[string]registry.Provider{
		"credential-path-provider": {
			Base:      "openai-compatible",
			APIKey:    credential,
			Transport: registry.Transport{BaseURL: server.URL + "/" + credential},
		},
	})
	client := llm.NewClient(llm.WithRegistry(r))

	stateDir := t.TempDir()
	sess, err := NewSession(
		client,
		testOpenAICompatProfile("credential-path-provider", "test-model", 100_000),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	muteNoteElicitation(sess)
	ctx := tripwireCtx(t)
	if output, err := sess.ProcessInput(ctx, "reply once", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	} else if output != "done" {
		t.Fatalf("ProcessInput output = %q, want done", output)
	}
	sess.Close()

	transcriptPath := schema.SessionTranscriptPath(stateDir, sess.ID())
	transcriptBytes, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("ReadFile transcript: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "transcript", transcriptBytes, credential)
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), transcriptPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	for i, entry := range entries {
		if entry.Turn.ResponseEndpoint != "" {
			t.Fatalf("transcript entry %d response_endpoint = %q, want omitted", i, entry.Turn.ResponseEndpoint)
		}
	}

	outputPath := filepath.Join(stateDir, "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}
	atifBytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile ATIF: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "ATIF", atifBytes, credential)
	for i, step := range readExportedATIF(t, outputPath).Steps {
		if endpoint, ok := step.Extra["response_endpoint"]; ok {
			t.Fatalf("ATIF step %d response_endpoint = %#v, want omitted", i, endpoint)
		}
	}
}

func TestExportATIF_ExcludesCredentialBearingResponseEndpoint(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "sessions", "test-sess.transcript.jsonl")
	const (
		endpointUser     = "endpoint-user-sentinel"
		endpointPassword = "endpoint-password-sentinel"
		endpointQuery    = "endpoint-query-sentinel"
		endpointFragment = "endpoint-fragment-sentinel"
	)
	credentialEndpoint := "https://" + endpointUser + ":" + endpointPassword +
		"@provider.test/v1/responses?credential=" + endpointQuery + "#" + endpointFragment
	wantEndpoint := "https://provider.test/v1/responses"

	resp := llm.Response{Message: llm.Assistant("done")}
	llm.StampEndpointURL(&resp, credentialEndpoint, llm.APILogCredentialMaterial{})
	if got, _ := resp.Raw["endpoint_url"].(string); got != wantEndpoint {
		t.Fatalf("response endpoint metadata = %q, want %q", got, wantEndpoint)
	}
	meta := completeAttemptMetadata(ModelAttemptMetadata{
		EndpointFamily: "openai_public",
	}, resp)

	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{
		ID: "test-sess", Model: "gpt-5.3-codex", CreatedAt: time.Date(2026, 7, 16, 0, 0, 0, 0, time.UTC),
	}, schema.Turn{
		Kind:                   schema.TurnAssistant,
		Message:                resp.Message,
		ResponseEndpointFamily: meta.EndpointFamily,
		ResponseEndpoint:       meta.EndpointURL,
		Timestamp:              time.Date(2026, 7, 16, 0, 0, 1, 0, time.UTC),
	})

	transcriptBytes, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("ReadFile transcript: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "transcript", transcriptBytes, endpointUser, endpointPassword, endpointQuery, endpointFragment)
	if !bytes.Contains(transcriptBytes, []byte(`"response_endpoint":"`+wantEndpoint+`"`)) {
		t.Fatalf("transcript omitted sanitized response endpoint: %s", transcriptBytes)
	}

	outputPath := filepath.Join(dir, "output", "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}
	atifBytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile ATIF: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "ATIF", atifBytes, endpointUser, endpointPassword, endpointQuery, endpointFragment)
	trajectory := readExportedATIF(t, outputPath)
	if got := trajectory.Steps[0].Extra["response_endpoint"]; got != wantEndpoint {
		t.Fatalf("ATIF response_endpoint = %#v, want %q", got, wantEndpoint)
	}
	if got := trajectory.Steps[0].Extra["response_endpoint_family"]; got != "openai_public" {
		t.Fatalf("ATIF response_endpoint_family = %#v, want openai_public", got)
	}
}

func TestExportATIF_SanitizesTranscriptResponseEndpoints(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "sessions", "test-sess.transcript.jsonl")
	const (
		endpointUser     = "endpoint-user-sentinel"
		endpointPassword = "endpoint-password-sentinel"
		endpointQuery    = "endpoint-query-sentinel"
		endpointFragment = "endpoint-fragment-sentinel"
	)
	credentialEndpoint := "https://" + endpointUser + ":" + endpointPassword +
		"@provider.test/v1/responses?credential=" + endpointQuery + "#" + endpointFragment

	var turns []schema.Turn
	for _, endpoint := range []string{credentialEndpoint, "://not-a-valid-endpoint?credential=" + endpointQuery} {
		turns = append(turns, schema.Turn{
			Kind:             schema.TurnAssistant,
			Message:          llm.Assistant("done"),
			ResponseEndpoint: endpoint,
			Timestamp:        time.Date(2026, 7, 17, 0, 0, 1, 0, time.UTC),
		})
	}
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{
		ID: "test-sess", Model: "custom-model", CreatedAt: time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC),
	}, turns...)

	outputPath := filepath.Join(dir, "output", "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}
	atifBytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile ATIF: %v", err)
	}
	assertEndpointSentinelsAbsent(t, "ATIF", atifBytes, endpointUser, endpointPassword, endpointQuery, endpointFragment)

	trajectory := readExportedATIF(t, outputPath)
	if got := trajectory.Steps[0].Extra["response_endpoint"]; got != "https://provider.test/v1/responses" {
		t.Fatalf("ATIF response_endpoint = %#v, want sanitized endpoint", got)
	}
	if _, ok := trajectory.Steps[1].Extra["response_endpoint"]; ok {
		t.Fatalf("ATIF persisted invalid response_endpoint: %#v", trajectory.Steps[1].Extra["response_endpoint"])
	}
}

func assertEndpointSentinelsAbsent(t *testing.T, artifact string, data []byte, sentinels ...string) {
	t.Helper()
	for _, sentinel := range sentinels {
		if bytes.Contains(data, []byte(sentinel)) {
			t.Fatalf("%s contains endpoint credential sentinel %q", artifact, sentinel)
		}
	}
}

func TestExportATIF_WritesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "sessions", "test-sess.transcript.jsonl")

	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	header := transcript.Header{
		SessionID:    "test-sess",
		Model:        "gpt-5.3-codex",
		BuildVersion: "v0.1.0",
		ProfileID:    "openai",
		CreatedAt:    ts,
	}

	tw, err := transcript.NewWriter(transcriptPath, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}

	_, err = tw.Record(schema.Turn{
		Kind:      schema.TurnUserInput,
		Message:   llm.User("Hello!"),
		Timestamp: ts,
	}, transcript.RecordOptions{Door: transcript.DoorBuffered})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	outputPath := filepath.Join(dir, "output", "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	var traj atif.Trajectory
	if err := json.Unmarshal(data, &traj); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if traj.SessionID != "test-sess" {
		t.Errorf("SessionID = %q, want %q", traj.SessionID, "test-sess")
	}
	if traj.SchemaVersion != "ATIF-v1.7" {
		t.Errorf("SchemaVersion = %q, want %q", traj.SchemaVersion, "ATIF-v1.7")
	}
	if len(traj.Steps) != 1 {
		t.Errorf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	if traj.Steps[0].Source != "user" {
		t.Errorf("Steps[0].Source = %q, want %q", traj.Steps[0].Source, "user")
	}
	if traj.Steps[0].Message != "Hello!" {
		t.Errorf("Steps[0].Message = %q, want %q", traj.Steps[0].Message, "Hello!")
	}
}

func TestExportATIF_ProviderHandleModes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	transcriptPath := filepath.Join(dir, "sessions", "test-sess.transcript.jsonl")

	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	header := transcript.Header{
		SessionID:    "test-sess",
		Model:        "gpt-5.3-codex",
		BuildVersion: "v0.1.0",
		ProfileID:    "openai",
		CreatedAt:    ts,
	}

	tw, err := transcript.NewWriter(transcriptPath, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if _, err := tw.Record(schema.Turn{
		Kind:           schema.TurnAssistant,
		Message:        llm.Assistant("done"),
		ResponseID:     "resp_raw_phase11",
		ResponseIDHash: "cont-handle-v1:response_id:phase11",
		Timestamp:      ts,
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	redactedPath := filepath.Join(dir, "output", "redacted.json")
	if err := exportATIF(transcriptPath, redactedPath, ""); err != nil {
		t.Fatalf("exportATIF redacted: %v", err)
	}
	redacted := readExportedATIF(t, redactedPath)
	if _, ok := redacted.Steps[0].Extra["response_id"]; ok {
		t.Fatalf("redacted export leaked response_id: %#v", redacted.Steps[0].Extra["response_id"])
	}
	if got := redacted.Steps[0].Extra["response_id_hash"]; got != "cont-handle-v1:response_id:phase11" {
		t.Fatalf("redacted response_id_hash = %#v, want hash", got)
	}

	rawPath := filepath.Join(dir, "output", "raw.json")
	if err := exportATIF(transcriptPath, rawPath, "raw-local"); err != nil {
		t.Fatalf("exportATIF raw-local: %v", err)
	}
	raw := readExportedATIF(t, rawPath)
	if got := raw.Steps[0].Extra["response_id"]; got != "resp_raw_phase11" {
		t.Fatalf("raw-local response_id = %#v, want raw response id", got)
	}
	if got := raw.Steps[0].Extra["response_id_hash"]; got != "cont-handle-v1:response_id:phase11" {
		t.Fatalf("raw-local response_id_hash = %#v, want hash", got)
	}
}

func readExportedATIF(t *testing.T, path string) atif.Trajectory {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var traj atif.Trajectory
	if err := json.Unmarshal(data, &traj); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	return traj
}

// A fork that starts with an empty transcript header saves the prompt it
// rendered to its meta. The export must record that prompt as the session's
// system prompt, or the trajectory loses the launch context entirely.
func TestExportATIF_ProjectsLaunchSystemPromptSavedInMeta(t *testing.T) {
	t.Parallel()
	const (
		id           = "launch-prompt-sess"
		launchPrompt = "You are the forked agent."
	)
	dir := t.TempDir()
	transcriptPath := schema.SessionTranscriptPath(dir, id)
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: id},
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("hello")})
	if err := schema.SaveSessionMeta(dir, schema.SessionMeta{ID: id, LaunchSystemPrompt: launchPrompt}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	outputPath := filepath.Join(dir, "trajectory.json")
	if err := exportATIF(transcriptPath, outputPath, ""); err != nil {
		t.Fatalf("exportATIF: %v", err)
	}
	if got := readExportedATIF(t, outputPath).Extra["system_prompt"]; got != launchPrompt {
		t.Fatalf("ATIF system_prompt = %#v, want the meta launch prompt %q", got, launchPrompt)
	}
}

// w3sub_writeATIFTranscript writes a minimal one-turn transcript and returns its
// path, so the exportATIF error-arm tests can reach the output-writing steps
// with valid upstream state.
func w3sub_writeATIFTranscript(t *testing.T, dir string) string {
	t.Helper()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: "sess", Model: "gpt-5.3-codex", ProfileID: "openai", CreatedAt: ts},
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("hi"), Timestamp: ts})
	return schema.SessionTranscriptPath(dir, "sess")
}

func TestW3Sub_ExportATIF_ErrorArms(t *testing.T) {
	t.Parallel()
	t.Run("invalid provider handle mode", func(t *testing.T) {
		dir := t.TempDir()
		src := w3sub_writeATIFTranscript(t, dir)
		if err := exportATIF(src, filepath.Join(dir, "out.json"), "not-a-real-mode"); err == nil {
			t.Fatalf("expected NormalizeProviderHandleMode error")
		}
	})

	t.Run("unreadable transcript", func(t *testing.T) {
		dir := t.TempDir()
		if err := exportATIF(filepath.Join(dir, "missing.jsonl"), filepath.Join(dir, "out.json"), ""); err == nil {
			t.Fatalf("expected read-transcript error")
		}
	})

	t.Run("output dir creation blocked by a file", func(t *testing.T) {
		dir := t.TempDir()
		src := w3sub_writeATIFTranscript(t, dir)
		// A regular file where a parent directory component is expected makes
		// MkdirAll fail.
		blocker := filepath.Join(dir, "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
			t.Fatalf("seed blocker: %v", err)
		}
		if err := exportATIF(src, filepath.Join(blocker, "child", "out.json"), ""); err == nil {
			t.Fatalf("expected MkdirAll error")
		}
	})

	t.Run("output path is a directory", func(t *testing.T) {
		dir := t.TempDir()
		src := w3sub_writeATIFTranscript(t, dir)
		outDir := filepath.Join(dir, "out.json")
		if err := os.Mkdir(outDir, 0o755); err != nil {
			t.Fatalf("seed out dir: %v", err)
		}
		if err := exportATIF(src, outDir, ""); err == nil {
			t.Fatalf("expected WriteFile error when output path is a directory")
		}
	})
}

func TestIdleLifecycleATIFPreservesTranscripts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		other bool
		link  func(string, string) error
	}{
		{"source", false, nil},
		{"source hard link", false, os.Link},
		{"source symlink", false, os.Symlink},
		{"another archive", true, nil},
		{"archive hard link", true, os.Link},
		{"archive symlink", true, os.Symlink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src := w3sub_writeATIFTranscript(t, root)
			target := src
			if tc.other {
				target, _ = transcripttest.SeedIdle(t, root, "other")
			}
			out := target
			if tc.link != nil {
				out = filepath.Join(root, "trajectory.json")
				if err := tc.link(target, out); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			exportErr := exportATIF(src, out, "")
			after, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("export changed transcript from %d bytes to %d: export=%v read=%v", len(before), len(after), exportErr, err)
			}
			if exportErr == nil {
				readExportedATIF(t, out)
			}
		})
	}
}

func TestIdleLifecycleATIFOverwritesPrivateExport(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := w3sub_writeATIFTranscript(t, root)
	out := filepath.Join(root, "trajectory.json")
	if err := os.WriteFile(out, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exportATIF(src, out, ""); err != nil {
		t.Fatal(err)
	}
	if len(readExportedATIF(t, out).Steps) == 0 {
		t.Fatal("empty trajectory")
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("private export permissions widened to %v", info.Mode())
	}
	t.Run("read-only", func(t *testing.T) {
		testperm.RequireUnwritableDirEnforced(t)
		previous := []byte("{}")
		if err := os.WriteFile(out, previous, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(out, 0o400); err != nil {
			t.Fatal(err)
		}
		exportErr := exportATIF(src, out, "")
		after, err := os.ReadFile(out)
		if !errors.Is(exportErr, os.ErrPermission) || err != nil || !bytes.Equal(previous, after) {
			t.Fatalf("read-only export: export=%v read=%v, saved %d bytes, now %d", exportErr, err, len(previous), len(after))
		}
	})
}

// The doctor's transcript refs are hand-off handles to the agent-side
// transcript tools: whatever non-empty TranscriptRef a doctor.Locate result
// carries must parse with this package's ref grammar (decodeRef /
// validIDToken) and name a project token the transcript tools' filesystem
// boundary accepts (identifier.ValidateProjectID). A bucket whose directory
// name cannot satisfy that grammar — legacy pure-hash names, colon- or
// backslash-bearing names — gets NO ref at all, never a ref the tools would
// reject. Those sessions stay fully locatable (session id, bucket, paths)
// and remain addressable through the doctor's own selector grammar, bare id
// or explicit proj: ref.
func TestDoctorEmittedRefsParseWithAgentRefGrammar(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	// "a\b", kept in a variable so no string literal containing a path
	// separator is handed to filepath.Join (gocritic filepathJoin).
	backslashBucket := `a\b`
	cases := []struct {
		name    string
		bucket  string
		wantRef bool
	}{
		// A well-formed Project.ID — the class every agent ref consumer admits.
		{name: "normal", bucket: transcripttest.NewBucketUnder(t, stateHome), wantRef: true},
		// Legacy pure-hash bucket dir: fails ValidateProjectID, so no ref.
		{name: "legacy-hex", bucket: filepath.Join(stateHome, "evener", "projects", "0123456789abcdef")},
		// Colons parse nowhere in the shared grammar (validIDToken rejects them).
		{name: "colon-named", bucket: filepath.Join(stateHome, "evener", "projects", "a:b")},
		// Backslash is a path separator on Windows; the doctor selector grammar
		// rejects it, so it is never promised as a ref either.
		{name: "backslash-named", bucket: filepath.Join(stateHome, "evener", "projects", backslashBucket)},
	}

	for _, tc := range cases {
		sid := writeDoctorFixtureSession(t, tc.bucket)
		paths, err := doctor.Locate(stateHome, sid)
		if err != nil {
			t.Fatalf("%s: bare-id Locate into %q: %v", tc.name, tc.bucket, err)
		}
		if !tc.wantRef {
			if paths.TranscriptRef != "" {
				t.Errorf("%s: bucket name %q is not consumable by the agent ref grammar; want no emitted ref, got %q",
					tc.name, filepath.Base(tc.bucket), paths.TranscriptRef)
			}
			continue
		}
		projectID, sessionID, err := transcriptsearch.DecodeRef(paths.TranscriptRef)
		if err != nil {
			t.Fatalf("%s: emitted ref %q does not parse with the agent ref grammar: %v", tc.name, paths.TranscriptRef, err)
		}
		if err := identifier.ValidateProjectID(projectID); err != nil {
			t.Fatalf("%s: emitted ref names project %q, which the transcript tools reject: %v", tc.name, projectID, err)
		}
		if projectID != filepath.Base(tc.bucket) || sessionID != sid {
			t.Errorf("%s: ref = %q/%q, want project %q session %q", tc.name, projectID, sessionID, filepath.Base(tc.bucket), sid)
		}
	}
}
