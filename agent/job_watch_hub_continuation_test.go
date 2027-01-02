package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

func openWatchReplay(t *testing.T, path string, limit int) (*transcriptindex.Index, transcriptindex.Window) {
	t.Helper()
	index, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	window, err := index.Latest(limit)
	if err != nil {
		t.Fatal(err)
	}
	return index, window
}

func TestManagerWatchAnswerContinuationReplay(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "A"}}}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "worker.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	appendEntry := func(e schema.Turn) {
		t.Helper()
		e.Format = schema.TurnFormatIdentity
		if _, err := w.Record(e, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []struct {
		id    string
		links []string
	}{{"A", nil}, {"B", []string{"A"}}, {"C", []string{"B"}}} {
		appendEntry(schema.Turn{TurnID: v.id, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User(v.id), AnswerToTurnIDs: v.links})
	}
	done := func(id string) {
		appendEntry(schema.Turn{TurnID: id, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCommunicate, CausalKnown: true, Communicate: &schema.CommunicateInfo{CallID: id, Message: id, EndTurn: true, EndReason: "done"}})
		appendEntry(schema.Turn{TurnID: id, Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}}}}})
	}
	done("C")
	for i := range 96 {
		done(fmt.Sprintf("unrelated-%d", i))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	index, window := openWatchReplay(t, path, 40)
	assertManagerLockAvailable := func() {
		jm.mu.Lock()
		defer jm.mu.Unlock()
	}
	lookup := func(_, _, _, ancestor, candidate string) (bool, error) {
		// A real index call also proves no lookup holds jm.mu.
		assertManagerLockAvailable()
		matches, _, err := index.AnswerContinuation(context.Background(), ancestor, candidate, nil)
		return matches, err
	}
	var winner appwire.SessionWatchUpdate
	for {
		for _, c := range slices.Backward(window.Candidates) {
			if c.Item.Observation == nil || c.Item.Observation.TerminalAccepted == nil {
				continue
			}
			m := *c.Item.Observation
			m.Ref, m.InstanceID, m.GenerationID, m.EntryID = ref, instance, generation, c.Item.TranscriptKey
			update := appwire.SessionWatchUpdate{Event: "communicate", Metadata: m}
			if c.TurnID == "C" {
				winner = update
				continue
			}
			if err := jm.onHubObservationLookup(watch.WatchID, update, false, lookup); err != nil {
				t.Fatal(err)
			}
		}
		if !window.HasOlder {
			break
		}
		window, err = index.Before(window.Candidates[0].Position, 40)
		if err != nil {
			t.Fatal(err)
		}
	}
	jm.mu.Lock()
	_, cfg, present := jm.watchConfigByIDLocked(watch.WatchID)
	retained := 0
	if present {
		retained = len(cfg.hubSeen)
	}
	jm.mu.Unlock()
	if !present || retained != 0 {
		t.Fatalf("unrelated completion retained state: present=%v retained=%d", present, retained)
	}
	if winner.Metadata.TurnID != "C" {
		t.Fatal("missing saved terminal")
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		var ctx context.Context
		var cancel context.CancelFunc
		if errors.Is(cause, context.Canceled) {
			ctx, cancel = context.WithCancel(t.Context())
			cancel()
		} else {
			ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		}
		err := jm.onHubObservationLookup(watch.WatchID, winner, true, func(_, _, _, ancestor, candidate string) (bool, error) {
			matches, _, err := index.AnswerContinuation(ctx, ancestor, candidate, nil)
			return matches, err
		})
		cancel()
		if !errors.Is(err, cause) || !managerWatchActive(jm, watch.WatchID) {
			t.Fatalf("lookup error must propagate without completion: want=%v got=%v", cause, err)
		}
	}
	// The answer inputs were never delivered to this watch. The saved lookup
	// establishes both edges even when the terminal arrives before older pages.
	if err := jm.onHubObservationLookup(watch.WatchID, winner, true, lookup); err != nil {
		t.Fatal(err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("recorded descendant did not complete watch")
	}
	if err := jm.onHubObservationLookup(watch.WatchID, winner, false, lookup); err != nil {
		t.Fatal(err)
	}
	completed, sends := 0, 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchID == watch.WatchID && event.Watch != nil && event.Watch.EndReason == "completed" {
			completed++
		}
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID {
			sends++
		}
	}
	if completed != 1 || sends != 1 {
		t.Fatalf("completed=%d sends=%d", completed, sends)
	}
	t.Run("replacement_during_lookup", func(t *testing.T) {
		old, err := jm.configureHubWatch(ref, instance, generation, "local:manager", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := jm.onHubObservation(old.WatchID, appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "A"}}}}); err != nil {
			t.Fatal(err)
		}
		var replacement string
		err = jm.onHubObservationLookup(old.WatchID, winner, true, func(_, _, _, ancestor, candidate string) (bool, error) {
			matches, _, err := index.AnswerContinuation(t.Context(), ancestor, candidate, nil)
			if err != nil {
				return false, err
			}
			next, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"question"}, true)
			if err != nil {
				return false, err
			}
			replacement = next.WatchID
			return matches, err
		})
		if err != nil {
			t.Fatal(err)
		}
		if managerWatchActive(jm, old.WatchID) || replacement == old.WatchID || !managerWatchActive(jm, replacement) {
			t.Fatal("lookup changed replacement lifetime")
		}
		for _, event := range loadJobStoreEvents(t, jm) {
			if event.WatchID == old.WatchID && event.Watch != nil && event.Watch.EndReason == "completed" {
				t.Fatal("replaced watch completed")
			}
		}
	})
}

func TestManagerWatchModelSwitchExecutionAnchor(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "execution A completed") })
	sess := newSession(t,
		withProfile(NewOpenAIProfile("gpt-5.4")),
		withAdapter(adapter),
		withConfig(SessionConfig{StateDir: t.TempDir(), testOnly: testConfig{skipGitSnapshot: true}}),
	)
	if _, err := sess.ProcessInput(t.Context(), "completed execution A", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if err := sess.SetModel("", "gpt-4.1-mini"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	_, window := openWatchReplay(t, sess.TranscriptPath(), 40)
	turns := projectAnchorWindow(window.Candidates)
	if len(turns) < 2 {
		t.Fatalf("indexed projection has %d turns, want completed execution plus model-switch turn", len(turns))
	}
	gapID := turns[len(turns)-1].ID
	executionID := ""
	var completedExecution, projectedModelSwitch bool
	for _, entry := range answerLinkRecords(t, sess) {
		if entry.TurnKind == schema.TurnSpanExecution && executionID == "" {
			executionID = entry.TurnID
		}
		if entry.Kind == schema.TurnCompletion && entry.Completion != nil && entry.Completion.Status == schema.TurnCompleted {
			completedExecution = true
		}
		if entry.TurnKind == schema.TurnSpanGap && entry.Kind == schema.TurnModelSwitch {
			projectedModelSwitch = true
		}
	}
	if !completedExecution || !projectedModelSwitch {
		t.Fatalf("canonical history lacks completed execution A or actual model-switch gap: completed=%v modelSwitch=%v", completedExecution, projectedModelSwitch)
	}

	const ref, instance, generation = "local:worker", "worker-instance", "1@worker"
	jm := sess.jobManager
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"question"}, true)
	if err != nil {
		t.Fatal(err)
	}
	update := appwire.SessionWatchUpdate{
		Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
		Snapshot: &appwire.ThreadReadResponse{
			BootGeneration:        generation,
			Snapshot:              &appwire.SnapshotIdentity{Incarnation: window.Incarnation, Length: window.Length},
			LatestExecutionTurnID: window.LatestExecutionTurnID,
			Thread:                appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}, Turns: turns},
		},
	}
	if err := jm.onHubObservation(watch.WatchID, update); err != nil {
		t.Fatalf("initial indexed snapshot: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatalf("accepted terminal observation for completed execution %q did not end watch across model-switch gap %q", executionID, gapID)
	}
	completed := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchID == watch.WatchID && event.Watch != nil && event.Watch.EndReason == "completed" {
			completed++
		}
	}
	if completed != 1 {
		t.Fatalf("durable completion count=%d, want exactly one", completed)
	}

	// Rebuild the exact producer history with a later canonical execution input
	// but no completion record, as after interruption. The model-switch gap and
	// completed A remain the real records generated above.
	unfinishedPath := filepath.Join(t.TempDir(), "unfinished.jsonl")
	writer, err := transcript.NewWriter(unfinishedPath, transcript.Header{SessionID: "unfinished-anchor"})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range answerLinkRecords(t, sess) {
		if _, err := writer.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Record(schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "execution-B", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("unfinished execution B")}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	_, unfinishedWindow := openWatchReplay(t, unfinishedPath, 40)
	if unfinishedWindow.LatestExecutionTurnID != "execution-B" {
		t.Fatalf("unfinished latest execution=%q, want execution-B", unfinishedWindow.LatestExecutionTurnID)
	}
	unfinishedTurns := projectAnchorWindow(unfinishedWindow.Candidates)
	unfinishedWatch, err := jm.configureHubWatch(ref+"-unfinished", instance, generation, "local:manager", []string{"question"}, true)
	if err != nil {
		t.Fatal(err)
	}
	unfinishedSnapshot := update
	unfinishedSnapshot.Metadata.Ref = ref + "-unfinished"
	unfinishedSnapshot.Snapshot = &appwire.ThreadReadResponse{
		BootGeneration:        generation,
		LatestExecutionTurnID: unfinishedWindow.LatestExecutionTurnID,
		Snapshot:              &appwire.SnapshotIdentity{Incarnation: unfinishedWindow.Incarnation, Length: unfinishedWindow.Length},
		Thread:                appwire.Thread{Evener: appwire.EvenerThread{Ref: ref + "-unfinished", InstanceID: instance}, Turns: unfinishedTurns},
	}
	if err := jm.onHubObservation(unfinishedWatch.WatchID, unfinishedSnapshot); err != nil {
		t.Fatalf("unfinished indexed snapshot: %v", err)
	}
	if !managerWatchActive(jm, unfinishedWatch.WatchID) {
		t.Fatal("accepted completion for old execution A completed later unfinished execution B")
	}

	activeWatch, err := jm.configureHubWatch(ref+"-active", instance, generation, "local:manager", []string{"question"}, true)
	if err != nil {
		t.Fatal(err)
	}
	activeUpdate := update
	activeUpdate.Metadata.Ref = ref + "-active"
	activeUpdate.Snapshot = &appwire.ThreadReadResponse{
		BootGeneration:        generation,
		LatestExecutionTurnID: executionID,
		Snapshot:              &appwire.SnapshotIdentity{Incarnation: window.Incarnation, Length: window.Length},
		Thread:                appwire.Thread{Evener: appwire.EvenerThread{Ref: ref + "-active", InstanceID: instance, ActiveTurnID: "active"}, Turns: turns},
	}
	if err := jm.onHubObservation(activeWatch.WatchID, activeUpdate); err != nil {
		t.Fatalf("active indexed snapshot: %v", err)
	}
	jm.mu.Lock()
	_, activeCfg, ok := jm.watchConfigByIDLocked(activeWatch.WatchID)
	jm.mu.Unlock()
	if !ok || activeCfg.hubTurnID != "active" {
		t.Fatalf("active watch anchor=%q, want active turn", activeCfg.hubTurnID)
	}
	if !managerWatchActive(jm, activeWatch.WatchID) {
		t.Fatal("historical terminal observation completed an active turn")
	}
}

func projectAnchorWindow(candidates []appitempaging.TranscriptItemCandidate) []appwire.Turn {
	var turns []appwire.Turn
	for _, candidate := range candidates {
		if len(turns) == 0 || turns[len(turns)-1].ID != candidate.TurnID {
			turn := candidate.Turn
			turn.Items = nil
			turns = append(turns, turn)
		}
		turns[len(turns)-1].Items = append(turns[len(turns)-1].Items, candidate.Item)
	}
	return turns
}

func TestManagerWatchAnswerIsNotCommunicate(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	items, _ := apptranscript.ProjectEntryParts("answer", 1, schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "answer", Kind: schema.TurnUserInput, Message: llm.User("answer"), AnswerToTurnIDs: []string{"question"}}, nil, nil, nil)
	if len(items) != 1 || items[0].Observation == nil {
		t.Fatal("missing actual input observation")
	}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "question"}, Turns: []appwire.Turn{{ID: "answer", Items: items}}}}}); err != nil {
		t.Fatal(err)
	}
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID {
			t.Fatal("accepted input created a communicate watch send")
		}
	}
	if !managerWatchActive(jm, watch.WatchID) {
		t.Fatal("accepted input completed watch")
	}
}

func TestManagerWatchResyncProjectedCompletion(t *testing.T) {
	t.Parallel()
	for _, active := range []string{"", "C"} {
		t.Run("resync_active_"+active, func(t *testing.T) {
			jm := newHubWatchManager(t)
			const ref, instance, generation = "local:worker", "instance", "7@worker"
			scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
			watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			deliver := func(u appwire.SessionWatchUpdate) {
				t.Helper()
				if err := jm.onHubObservation(watch.WatchID, u); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := func(active string, turns []appwire.Turn) appwire.SessionWatchUpdate {
				return appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: active}, Turns: turns}}}
			}
			old := managerProjectedTerminalItem(t, "A")
			deliver(snapshot("B", []appwire.Turn{{ID: "A", Items: []appwire.ThreadItem{old}}, {ID: "B"}}))
			if !managerWatchActive(jm, watch.WatchID) {
				t.Fatal("old A completed B watch")
			}
			deliver(appwire.SessionWatchUpdate{Metadata: scope, Notification: &appwire.Notification{Method: appwire.NotifyEvenerThreadResync}})
			// Write and project B only after interruption. No synthetic EntryID or
			// original execution boot is injected into the real projected observation.
			winner := managerProjectedTerminalItem(t, "B")
			recovered := snapshot(active, []appwire.Turn{{ID: "A", Items: []appwire.ThreadItem{old}}, {ID: "B", Items: []appwire.ThreadItem{winner}}})
			if active != "" {
				recovered.Snapshot.Thread.Turns = append(recovered.Snapshot.Thread.Turns, appwire.Turn{ID: active})
			}
			deliver(recovered)
			if managerWatchActive(jm, watch.WatchID) {
				t.Fatal("real projected B terminal in resync did not complete watch")
			}
			deliver(recovered)
			live := *winner.Observation
			live.Ref, live.InstanceID, live.GenerationID = ref, instance, generation
			live.EntryID = winner.TranscriptKey // The live hub adapter's recorded item identity.
			deliver(appwire.SessionWatchUpdate{Event: "communicate", Metadata: live})
			completed, sends := 0, 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.WatchID == watch.WatchID && event.Watch != nil && event.Watch.EndReason == "completed" {
					completed++
				}
				if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID {
					sends++
				}
			}
			// A resync re-reads authoritative state while the drain continues,
			// so it owes no interruption notice; only the completion sends.
			if completed != 1 || sends != 1 {
				t.Fatalf("completed=%d sends=%d, want one completion and no interruption notice", completed, sends)
			}
			if winner.Observation.EntryID != "" || winner.Observation.GenerationID != "" {
				t.Fatal("snapshot adaptation modified recorded provenance")
			}
		})
	}
}

func managerProjectedTerminalItem(t *testing.T, turnID string) appwire.ThreadItem {
	t.Helper()
	path := filepath.Join(t.TempDir(), "terminal.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	for _, entry := range []schema.Turn{
		{Format: schema.TurnFormatIdentity, TurnID: turnID, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call-" + turnID, Name: "communicate", Arguments: []byte(`{"message":"result"}`)}}}}},
		{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnCommunicate, CausalKnown: true, Communicate: &schema.CommunicateInfo{CallID: "call-" + turnID, Message: "result", EndTurn: true, EndReason: "done"}},
		{Format: schema.TurnFormatIdentity, TurnID: turnID, Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-" + turnID, Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}}}}},
	} {
		if _, err := w.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	index, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	window, err := index.Latest(20)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range window.Candidates {
		item := candidate.Item
		if item.Observation == nil {
			continue
		}
		m := item.Observation
		if m.EntryID != "" || item.TranscriptKey == "" || m.TurnID != turnID || m.TerminalAccepted == nil || !*m.TerminalAccepted {
			t.Fatalf("unexpected real projection: %+v metadata=%+v", item, m)
		}
		return item
	}
	t.Fatal("no projected terminal observation")
	return appwire.ThreadItem{}
}

func TestManagerWatchPagedCompletionReplay(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "instance", "7@worker"
	scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	deliver := func(u appwire.SessionWatchUpdate) {
		t.Helper()
		if err := jm.onHubObservation(watch.WatchID, u); err != nil {
			t.Fatal(err)
		}
	}
	deliver(appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "B"}, Turns: []appwire.Turn{{ID: "B"}}}}})
	deliver(appwire.SessionWatchUpdate{Metadata: scope, Notification: &appwire.Notification{Method: appwire.NotifyEvenerThreadResync}})
	old, winner, newer := managerProjectedTerminalItem(t, "A"), managerProjectedTerminalItem(t, "B"), managerProjectedTerminalItem(t, "C")
	// Latest recovery window contains only C. Older pages produce ordinary
	// recorded communicate evidence, not a manufactured latest-work snapshot.
	deliver(appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "C"}, Turns: []appwire.Turn{{ID: "C", Items: []appwire.ThreadItem{newer}}}}}})
	itemUpdate := func(item appwire.ThreadItem) appwire.SessionWatchUpdate {
		m := *item.Observation
		m.Ref, m.InstanceID, m.GenerationID, m.EntryID = ref, instance, generation, item.TranscriptKey
		return appwire.SessionWatchUpdate{Event: "communicate", Metadata: m}
	}
	deliver(itemUpdate(old))
	deliver(itemUpdate(newer))
	if !managerWatchActive(jm, watch.WatchID) {
		t.Fatal("A or C completed the B watch")
	}
	deliver(itemUpdate(winner))
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("paged B evidence did not complete the watch")
	}
	deliver(itemUpdate(winner)) // Duplicate live history/updated after replay.
	deliver(itemUpdate(newer))
	completed, sends := 0, 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchID == watch.WatchID && event.Watch != nil && event.Watch.EndReason == "completed" {
			completed++
		}
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID {
			sends++
		}
	}
	// A resync re-reads authoritative state while the drain continues, so it
	// owes no interruption notice; only the completion sends.
	if completed != 1 || sends != 1 {
		t.Fatalf("completed=%d sends=%d, want one completion and no interruption notice", completed, sends)
	}
}

func TestManagerWatchCompletionExecutionBoundary(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "question_pending"}[pending], func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(c *SessionConfig) { c.Manager = true })
			jm := root.jobManager
			const ref, instance, generation = "local:worker", "worker-instance", "2@worker"
			w, err := jm.configureHubWatch(ref, instance, generation, "local:manager", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			accepted := true
			done := func(turn, id string) appwire.SessionObservationMetadata {
				return appwire.SessionObservationMetadata{TurnID: turn, EntryID: id, EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true}
			}
			old := done("A", "old")
			snapshot := func(active string, turns []appwire.Turn) {
				t.Helper()
				if err := jm.onHubObservation(w.WatchID, appwire.SessionWatchUpdate{Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}, Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: active, AskPending: pending}, Turns: turns}}}); err != nil {
					t.Fatal(err)
				}
			}
			snapshot("B", []appwire.Turn{{ID: "A", Items: []appwire.ThreadItem{{Observation: &old}}}, {ID: "B"}})
			if !managerWatchActive(jm, w.WatchID) {
				t.Fatal("historical A completed watch for B")
			}
			live := func(m appwire.SessionObservationMetadata) {
				t.Helper()
				m.Ref, m.InstanceID, m.GenerationID = ref, instance, generation
				if err := jm.onHubObservation(w.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: m}); err != nil {
					t.Fatal(err)
				}
			}
			live(old)
			if !managerWatchActive(jm, w.WatchID) {
				t.Fatal("live historical A completed watch for B")
			}
			jm.suspendHubWatch(w.WatchID)
			newer := done("C", "newer")
			snapshot("C", []appwire.Turn{{ID: "C", Items: []appwire.ThreadItem{{Observation: &newer}}}})
			live(newer)
			if !managerWatchActive(jm, w.WatchID) {
				t.Fatal("resync rebound B watch to C")
			}
			winner := done("B", "winner")
			if pending {
				snapshot("C", []appwire.Turn{{ID: "B", Items: []appwire.ThreadItem{{Observation: &winner}}}, {ID: "C"}})
			} else {
				live(winner)
			}
			live(winner)
			if managerWatchActive(jm, w.WatchID) {
				t.Fatal("matching accepted B did not complete")
			}
			completed := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.WatchSend != nil && event.WatchSend.Key.WatchID == w.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/2@worker/winner:communicate:completed" && !event.WatchSend.EndNotice {
					completed++
				}
			}
			if completed != 1 {
				t.Fatalf("completion deliveries=%d, want one", completed)
			}
		})
	}
}

func TestManagerWatchIdleLatestWork(t *testing.T) {
	for _, unfinished := range []bool{false, true} {
		t.Run(map[bool]string{false: "prior_boot_done", true: "later_unfinished"}[unfinished], func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(c *SessionConfig) { c.Manager = true })
			jm := root.jobManager
			w, err := jm.configureHubWatch("local:worker", "instance", "2@worker", "local:manager", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			accepted := true
			m := appwire.SessionObservationMetadata{GenerationID: "1@worker", TurnID: "A", EntryID: "old", EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true}
			turns := []appwire.Turn{{ID: "A", Items: []appwire.ThreadItem{{Observation: &m}}}}
			latestExecution := "A"
			if unfinished {
				turns = append(turns, appwire.Turn{ID: "B"})
				latestExecution = "B"
			}
			if err := jm.onHubObservation(w.WatchID, appwire.SessionWatchUpdate{Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "instance", GenerationID: "2@worker"}, Snapshot: &appwire.ThreadReadResponse{BootGeneration: "2@worker", LatestExecutionTurnID: latestExecution, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:worker", InstanceID: "instance"}, Turns: turns}}}); err != nil {
				t.Fatal(err)
			}
			if managerWatchActive(jm, w.WatchID) != unfinished {
				t.Fatalf("active=%v want %v", managerWatchActive(jm, w.WatchID), unfinished)
			}
			if m.GenerationID != "1@worker" {
				t.Fatal("recorded provenance changed")
			}
		})
	}
}

// A same-target history rotation reaches the watcher as a fresh snapshot with
// a new epoch and incarnation (the hub re-anchors its subscription and sends
// the rebuilt cut). The consumer must re-anchor its held cut on it and keep
// the watch alive: the rebuilt window replays under the watch's own delivery
// dedup, and a terminal verdict recorded in the rebuilt history still
// completes the watch (job-control.md: index contention or rebuilding recovers
// without re-registration).
func TestManagerWatchConsumesRotatedHistorySnapshot(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	observed := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "turn-a-item", TurnID: "A", CausalKnown: true}
	initial := appwire.SessionWatchUpdate{
		Snapshot: &appwire.ThreadReadResponse{
			BootGeneration: generation,
			Epoch:          1,
			Snapshot:       &appwire.SnapshotIdentity{Incarnation: "history-a", Length: 1},
			Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "A"}, Turns: []appwire.Turn{{
				ID:    "A",
				Items: []appwire.ThreadItem{{ID: "turn-a-item", TranscriptKey: "turn-a-item", Observation: &observed}},
			}}},
		},
		Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
	}
	stream := make(chan appwire.SessionWatchUpdate, 4)
	stream <- initial
	base := &managerRecoverClient{
		view:    appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		streams: make(chan chan appwire.SessionWatchUpdate, 1),
		watches: make(chan struct{}, 1),
		ended:   make(chan struct{}, 1),
	}
	base.streams <- stream
	root.SetHubClient(base)
	res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"communicate"}, "completion": true}})
	if err != nil {
		t.Fatal(err)
	}
	watchID := res.(tool.StateResult).State.(watch.ToolResult).WatchID
	<-base.watches
	jm := root.jobManager
	if jm == nil {
		t.Fatal("missing journal owner")
	}

	// The history rotates: same target, new epoch and incarnation, and the
	// rebuilt window now records the turn's terminal verdict.
	accepted := true
	terminal := observed
	terminal.EntryID, terminal.TerminalAccepted, terminal.EndTurn, terminal.EndReason = "terminal:A", &accepted, true, "done"
	rotated := appwire.SessionWatchUpdate{
		Snapshot: &appwire.ThreadReadResponse{
			BootGeneration: generation,
			Epoch:          2,
			Snapshot:       &appwire.SnapshotIdentity{Incarnation: "history-b", Length: 2},
			Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "A"}, Turns: []appwire.Turn{{
				ID: "A",
				Items: []appwire.ThreadItem{
					{ID: "turn-a-item", TranscriptKey: "turn-a-item", Observation: &observed},
					{ID: "terminal:A", TranscriptKey: "terminal:A", Observation: &terminal},
				},
			}}},
		},
		Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
	}
	stream <- rotated

	awaitWithin(t, hubWatchTestHangGuard, "watch completion on the rotated history", func() { <-base.ended })
	if got := countWatchSends(t, jm, watchID, instance+"/"+generation+"/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries on the rotated history=%d, want 1 (the rebuilt window recorded the terminal verdict)", got)
	}
}

// Within one history — same epoch and incarnation — a snapshot shorter than
// the held cut is truncation: the observation ends immediately with a
// durable end notice and re-registration guidance, never an inferred verdict
// (job-control.md).
func TestManagerWatchTruncatedHistoryEndsObservation(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	held := appwire.SessionWatchUpdate{
		Snapshot: &appwire.ThreadReadResponse{
			BootGeneration: generation,
			Epoch:          1,
			Snapshot:       &appwire.SnapshotIdentity{Incarnation: "history-a", Length: 2},
			Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "A"}, Turns: []appwire.Turn{{
				ID: "A",
				Items: []appwire.ThreadItem{
					{ID: "turn-a-1", TranscriptKey: "turn-a-1", Observation: &appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "turn-a-1", TurnID: "A", CausalKnown: true}},
					{ID: "turn-a-2", TranscriptKey: "turn-a-2", Observation: &appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "turn-a-2", TurnID: "A", CausalKnown: true}},
				},
			}}},
		},
		Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
	}
	truncated := held
	truncated.Snapshot = &appwire.ThreadReadResponse{
		BootGeneration: generation,
		Epoch:          1,
		Snapshot:       &appwire.SnapshotIdentity{Incarnation: "history-a", Length: 1},
		Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "A"}, Turns: []appwire.Turn{{
			ID:    "A",
			Items: []appwire.ThreadItem{{ID: "turn-a-1", TranscriptKey: "turn-a-1", Observation: &appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "turn-a-1", TurnID: "A", CausalKnown: true}}},
		}}},
	}
	stream := make(chan appwire.SessionWatchUpdate, 4)
	stream <- held
	base := &managerRecoverClient{
		view:    appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		streams: make(chan chan appwire.SessionWatchUpdate, 1),
		watches: make(chan struct{}, 1),
		ended:   make(chan struct{}, 1),
	}
	base.streams <- stream
	root.SetHubClient(base)
	res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"communicate"}, "completion": true}})
	if err != nil {
		t.Fatal(err)
	}
	watchID := res.(tool.StateResult).State.(watch.ToolResult).WatchID
	<-base.watches
	jm := root.jobManager
	if jm == nil {
		t.Fatal("missing journal owner")
	}

	stream <- truncated
	awaitWithin(t, hubWatchTestHangGuard, "durable end on truncated history", func() { <-base.ended })
	if jm.hubWatchPresent(watchID) {
		t.Fatal("truncated history left the watch armed")
	}
	if got := countWatchSends(t, jm, watchID, ref+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

// The scripted boundary is the external hub peer, not watch recovery. Successful
// verdicts traverse real persisted answer inputs with the production index.
type continuationRecoveryPeer struct {
	invoke func(context.Context, appwire.SessionOperationRequest, int) (appwire.SessionOperationResponse, error)
	calls  atomic.Int32
}

func (*continuationRecoveryPeer) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, nil
}
func (*continuationRecoveryPeer) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	panic("continuation recovery must not re-register the subscription")
}
func (p *continuationRecoveryPeer) Invoke(ctx context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return p.invoke(ctx, r, int(p.calls.Add(1)))
}

type continuationRecoveryFixture struct {
	root              *Session
	id                string
	initial, terminal appwire.SessionWatchUpdate
	updates           chan appwire.SessionWatchUpdate
	peer              *continuationRecoveryPeer
	index             *transcriptindex.Index
	done              chan struct{}
}

func newContinuationRecoveryFixture(t *testing.T, replay bool) *continuationRecoveryFixture {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(c *SessionConfig) { c.Manager = true })
	path := filepath.Join(t.TempDir(), "worker.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []schema.Turn{
		{TurnID: "A", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("A")},
		{TurnID: "B", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("B"), AnswerToTurnIDs: []string{"A"}},
		{TurnID: "C", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("C"), AnswerToTurnIDs: []string{"B"}},
		{TurnID: "C", Kind: schema.TurnCommunicate, CausalKnown: true, Communicate: &schema.CommunicateInfo{CallID: "terminal", Message: "result", EndTurn: true, EndReason: "done"}},
		{TurnID: "C", Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "terminal", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}}}}},
	} {
		e.Format = schema.TurnFormatIdentity
		if _, err := w.Record(e, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	index, window := openWatchReplay(t, path, 20)
	scope := appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "instance", GenerationID: "7@worker"}
	snapshot := &appwire.ThreadReadResponse{BootGeneration: scope.GenerationID, Epoch: 3, Snapshot: &appwire.SnapshotIdentity{Incarnation: window.Incarnation, Length: window.Length}, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: scope.Ref, InstanceID: scope.InstanceID, ActiveTurnID: "A"}}}
	var winner appwire.ThreadItem
	for _, c := range window.Candidates {
		if c.Item.Observation != nil && c.Item.Observation.TerminalAccepted != nil && *c.Item.Observation.TerminalAccepted {
			winner = c.Item
		}
	}
	if winner.Observation == nil {
		t.Fatal("persisted terminal not projected")
	}
	m := *winner.Observation
	m.Ref, m.InstanceID, m.GenerationID, m.EntryID = scope.Ref, scope.InstanceID, scope.GenerationID, winner.TranscriptKey
	f := &continuationRecoveryFixture{root: root, initial: appwire.SessionWatchUpdate{Metadata: scope, Snapshot: snapshot}, terminal: appwire.SessionWatchUpdate{Event: "communicate", Metadata: m}, updates: make(chan appwire.SessionWatchUpdate, 8), index: index, done: make(chan struct{})}
	if replay {
		snapshot.Thread.Turns = []appwire.Turn{{ID: "C", Items: []appwire.ThreadItem{winner}}}
	} else {
		f.updates <- f.terminal
	}
	watch, err := root.jobManager.configureHubWatch(scope.Ref, scope.InstanceID, scope.GenerationID, "local:manager", []string{"question"}, true)
	if err != nil {
		t.Fatal(err)
	}
	f.id = watch.WatchID
	f.peer = &continuationRecoveryPeer{}
	f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, _ int) (appwire.SessionOperationResponse, error) {
		return f.verdict(ctx, r)
	}
	root.SetHubClient(f.peer)
	return f
}
func (f *continuationRecoveryFixture) verdict(ctx context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	q := r.Read.AnswerContinuation
	matches, cut, err := f.index.AnswerContinuation(ctx, q.AncestorTurnID, q.CandidateTurnID, r.Read.HeldSnapshot)
	if err != nil {
		return appwire.SessionOperationResponse{}, err
	}
	read := *f.initial.Snapshot
	read.Snapshot = &cut
	read.Thread.Turns = nil // No later snapshot can supply the failed candidate.
	read.AnswerContinuation = &appwire.AnswerContinuationVerdict{AncestorTurnID: q.AncestorTurnID, CandidateTurnID: q.CandidateTurnID, Matches: matches}
	versioned := appwire.HistoryReadResponse(read)
	return appwire.SessionOperationResponse{Read: &versioned}, nil
}
func (f *continuationRecoveryFixture) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	if !f.root.installHubWatchSubscription(f.root.jobManager, f.id, cancel) {
		t.Fatal("subscription not installed")
	}
	t.Cleanup(func() { cancel(); <-f.done })
	f.root.mu.Lock()
	boundSignal := f.root.hub.WatchSignal()
	f.root.mu.Unlock()
	go func() {
		defer close(f.done)
		f.root.consumeHubWatch(ctx, f.id, appwire.SessionWatchRequest{Ref: "local:worker", Completion: true}, "local:manager", "manager-instance", boundSignal, hubWatchStream{updates: f.updates}, f.initial)
	}()
}
func (f *continuationRecoveryFixture) wait(t *testing.T) {
	t.Helper()
	select {
	case <-f.done:
	case <-t.Context().Done():
		t.Fatal("consumer did not finish")
	}
}
func (f *continuationRecoveryFixture) counts(t *testing.T) (completed, ends, interruptions int) {
	t.Helper()
	completionSends := 0
	for _, event := range loadJobStoreEvents(t, f.root.jobManager) {
		if event.WatchID == f.id && event.Watch != nil && event.Watch.EndReason == "completed" {
			completed++
		}
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == f.id {
			if event.WatchSend.TriggerIdentity == hubObservationIdentity(f.terminal.Metadata)+":communicate:completed" {
				completionSends++
			}
			if event.WatchSend.EndNotice {
				ends++
			}
			if event.WatchSend.TriggerIdentity == "local:worker#interruption" {
				interruptions++
			}
		}
	}
	if completionSends != completed {
		t.Fatalf("durable completions=%d completion sends=%d", completed, completionSends)
	}
	return
}

// Mutation caught: either consumer error arm ends the watch after the first
// continuation call, or recovery discards the failed candidate and re-reads latest.
func TestManagerWatchContinuationRecoveryTransient(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{true, false} {
		name := "live"
		if replay {
			name = "initial_replay"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newContinuationRecoveryFixture(t, replay)
			f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, n int) (appwire.SessionOperationResponse, error) {
				if n == 1 {
					return appwire.SessionOperationResponse{}, appwire.InternalError(transcriptindex.ErrLockBusy.Error())
				}
				return f.verdict(ctx, r)
			}
			f.updates <- f.terminal // A duplicate after replay/live evidence must not deliver twice.
			f.start(t)
			f.wait(t)
			completed, ends, interruptions := f.counts(t)
			if completed != 1 || ends != 0 || interruptions != 1 || f.peer.calls.Load() != 2 {
				t.Fatalf("completion=%d end_notices=%d interruptions=%d lookups=%d, want 1/0/1/2", completed, ends, interruptions, f.peer.calls.Load())
			}
		})
	}
}

// Mutation caught: removing the finite limit or ending without a durable notice.
func TestManagerWatchContinuationRecoveryExhaustion(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{true, false} {
		t.Run(strconv.FormatBool(replay), func(t *testing.T) {
			t.Parallel()
			f := newContinuationRecoveryFixture(t, replay)
			f.peer.invoke = func(context.Context, appwire.SessionOperationRequest, int) (appwire.SessionOperationResponse, error) {
				return appwire.SessionOperationResponse{}, appwire.InternalError(transcriptindex.ErrLockBusy.Error())
			}
			f.start(t)
			f.wait(t)
			completed, ends, interruptions := f.counts(t)
			if completed != 0 || ends != 1 || interruptions != 1 || f.peer.calls.Load() != 5 {
				t.Fatalf("completion=%d end_notices=%d interruptions=%d lookups=%d, want 0/1/1/5", completed, ends, interruptions, f.peer.calls.Load())
			}
		})
	}
}

// Mutation caught: treating the operation deadline as watch cancellation, or
// refusing the typed transient wire errors that the history reader can return.
func TestManagerWatchContinuationRecoveryCallFailures(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"deadline", "locked", "rebuilding", "unavailable", "transport"} {
		for _, replay := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%v", kind, replay), func(t *testing.T) {
				t.Parallel()
				f := newContinuationRecoveryFixture(t, replay)
				f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, n int) (appwire.SessionOperationResponse, error) {
					if n > 1 {
						return f.verdict(ctx, r)
					}
					var err error
					switch kind {
					case "deadline":
						<-ctx.Done() // Await the real production operation budget.
						err = ctx.Err()
					case "locked":
						err = appwire.TranscriptIndexLocked()
					case "rebuilding":
						err = appwire.WireError{Code: appwire.CodeInternalError, Data: map[string]any{"evenerErrorInfo": string(appwire.ErrorTranscriptIndexRebuilding)}}
					case "unavailable":
						err = appwire.Unavailable("peer unavailable")
					case "transport":
						err = appwire.TransportFailureError{WireError: appwire.InvalidParams("transport closed")}
					}
					return appwire.SessionOperationResponse{}, err
				}
				f.start(t)
				f.wait(t)
				completed, ends, interruptions := f.counts(t)
				if completed != 1 || ends != 0 || interruptions != 1 || f.peer.calls.Load() != 2 {
					t.Fatalf("completion=%d end_notices=%d interruptions=%d lookups=%d", completed, ends, interruptions, f.peer.calls.Load())
				}
			})
		}
	}
}

// Mutation caught: retrying permanent request/response defects or accepting a
// relaxed fence after a transient call. Every corrupt reply starts as a real
// indexed positive verdict before exactly one evidence field is changed.
func TestManagerWatchContinuationRecoveryPermanent(t *testing.T) {
	t.Parallel()
	for _, defect := range []string{"invalid_params", "invalid_request", "unknown_method", "history_failed", "missing_read", "missing_verdict", "ancestor", "candidate", "ref", "instance", "generation", "epoch", "missing_snapshot", "incarnation", "truncation"} {
		for _, replay := range []bool{true, false} {
			for _, transientFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/replay_%v/retry_%v", defect, replay, transientFirst), func(t *testing.T) {
					t.Parallel()
					f := newContinuationRecoveryFixture(t, replay)
					f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, n int) (appwire.SessionOperationResponse, error) {
						if transientFirst && n == 1 {
							return appwire.SessionOperationResponse{}, appwire.InternalError(transcriptindex.ErrLockBusy.Error())
						}
						result, err := f.verdict(ctx, r)
						if err != nil {
							return result, err
						}
						switch defect {
						case "invalid_params":
							err = appwire.InvalidParams("invalid query")
						case "invalid_request":
							err = appwire.InvalidRequest("refused")
						case "unknown_method":
							err = appwire.MethodNotFound("thread/read")
						case "history_failed":
							err = appwire.WireError{Code: appwire.CodeInternalError, Data: map[string]any{"evenerErrorInfo": string(appwire.ErrorTranscriptHistoryFailed)}}
						case "missing_read":
							result.Read = nil
						case "missing_verdict":
							result.Read.AnswerContinuation = nil
						case "ancestor":
							result.Read.AnswerContinuation.AncestorTurnID = "other"
						case "candidate":
							result.Read.AnswerContinuation.CandidateTurnID = "other"
						case "ref":
							result.Read.Thread.Evener.Ref = "local:other"
						case "instance":
							result.Read.Thread.Evener.InstanceID = "other"
						case "generation":
							result.Read.BootGeneration = "8@worker"
						case "epoch":
							result.Read.Epoch++
						case "missing_snapshot":
							result.Read.Snapshot = nil
						case "incarnation":
							result.Read.Snapshot.Incarnation = "other"
						case "truncation":
							result.Read.Snapshot.Length--
						}
						return result, err
					}
					f.start(t)
					f.wait(t)
					completed, ends, interruptions := f.counts(t)
					wantCalls, wantInterruptions := int32(1), 0
					if transientFirst {
						wantCalls, wantInterruptions = 2, 1
					}
					if completed != 0 || ends != 1 || interruptions != wantInterruptions || f.peer.calls.Load() != wantCalls {
						t.Fatalf("completion=%d end_notices=%d interruptions=%d lookups=%d", completed, ends, interruptions, f.peer.calls.Load())
					}
				})
			}
		}
	}
}

// A stale held cut is not a permanent defect: the consumer reads the fresh cut
// and re-asks the same verdict, so the watch completes instead of staying armed
// (issue #5669).
func TestManagerWatchContinuationRecoveryStaleCutRearms(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{true, false} {
		t.Run(strconv.FormatBool(replay), func(t *testing.T) {
			t.Parallel()
			f := newContinuationRecoveryFixture(t, replay)
			var continuations atomic.Int32
			f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, _ int) (appwire.SessionOperationResponse, error) {
				if err := r.Validate(); err != nil {
					t.Errorf("scripted peer received an invalid session-operation request: %v", err)
					return appwire.SessionOperationResponse{}, err
				}
				if r.Turns != nil {
					page := appwire.ThreadHistoryTurnsListResponse{
						Snapshot:       &appwire.SnapshotIdentity{Incarnation: f.initial.Snapshot.Snapshot.Incarnation, Length: f.initial.Snapshot.Snapshot.Length},
						Epoch:          f.initial.Snapshot.Epoch,
						BootGeneration: f.initial.Snapshot.BootGeneration,
					}
					return appwire.SessionOperationResponse{Turns: &page}, nil
				}
				if continuations.Add(1) == 1 {
					return appwire.SessionOperationResponse{}, appwire.TranscriptItemCursorStale()
				}
				return f.verdict(ctx, r)
			}
			f.start(t)
			f.wait(t)
			completed, ends, interruptions := f.counts(t)
			if completed != 1 || ends != 0 || interruptions != 0 || f.peer.calls.Load() != 3 {
				t.Fatalf("completion=%d end_notices=%d interruptions=%d lookups=%d, want 1/0/0/3", completed, ends, interruptions, f.peer.calls.Load())
			}
		})
	}
}

// An index repair that completes behind the continuation retry replaces the
// held cut. The stale answer must not discard the candidate and leave the
// completion watch armed with no snapshot coming: the consumer reads the fresh
// cut and re-asks the same verdict against it (issue #5669).
func TestManagerWatchContinuationRecoveryStaleCutReAsksFreshCut(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{true, false} {
		t.Run(strconv.FormatBool(replay), func(t *testing.T) {
			t.Parallel()
			f := newContinuationRecoveryFixture(t, replay)
			const repairedIncarnation = "history-repaired"
			repaired := *f.initial.Snapshot
			repaired.Epoch++
			repaired.Snapshot = &appwire.SnapshotIdentity{Incarnation: repairedIncarnation, Length: f.initial.Snapshot.Snapshot.Length}
			repaired.Thread.Turns = nil
			var continuations, freshReads atomic.Int32
			f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, _ int) (appwire.SessionOperationResponse, error) {
				if err := r.Validate(); err != nil {
					t.Errorf("scripted peer received an invalid session-operation request: %v", err)
					return appwire.SessionOperationResponse{}, err
				}
				if r.Turns != nil {
					freshReads.Add(1)
					if r.Read != nil {
						t.Errorf("fresh-cut request carried a read: %+v", r.Read)
					}
					page := appwire.ThreadHistoryTurnsListResponse{
						Snapshot:       &appwire.SnapshotIdentity{Incarnation: repairedIncarnation, Length: repaired.Snapshot.Length},
						Epoch:          repaired.Epoch,
						BootGeneration: repaired.BootGeneration,
					}
					return appwire.SessionOperationResponse{Turns: &page}, nil
				}
				switch continuations.Add(1) {
				case 1:
					return appwire.SessionOperationResponse{}, appwire.TranscriptIndexRebuilding()
				case 2:
					return appwire.SessionOperationResponse{}, appwire.TranscriptItemCursorStale()
				}
				if r.Read.HeldSnapshot == nil || r.Read.HeldSnapshot.Incarnation != repairedIncarnation {
					t.Errorf("re-asked continuation held cut = %+v, want %q", r.Read.HeldSnapshot, repairedIncarnation)
				}
				query := r.Read.AnswerContinuation
				read := repaired
				read.AnswerContinuation = &appwire.AnswerContinuationVerdict{
					AncestorTurnID:  query.AncestorTurnID,
					CandidateTurnID: query.CandidateTurnID,
					Matches:         true,
				}
				versioned := appwire.HistoryReadResponse(read)
				return appwire.SessionOperationResponse{Read: &versioned}, nil
			}
			f.start(t)
			f.wait(t)
			completed, ends, interruptions := f.counts(t)
			if completed != 1 || ends != 0 || interruptions != 1 || continuations.Load() != 3 || freshReads.Load() != 1 {
				t.Fatalf("completion=%d end_notices=%d interruptions=%d continuation_calls=%d fresh_reads=%d, want 1/0/1/3/1", completed, ends, interruptions, continuations.Load(), freshReads.Load())
			}
		})
	}
}

// A transient failure reading the fresh cut must use the same bounded retry
// budget as the verdict call: the candidate stays intact and is only re-asked
// after a valid cut is acquired (issue #5669).
func TestManagerWatchContinuationRecoveryFreshCutRetriesTransient(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{true, false} {
		t.Run(strconv.FormatBool(replay), func(t *testing.T) {
			t.Parallel()
			f := newContinuationRecoveryFixture(t, replay)
			const repairedIncarnation = "history-repaired"
			repairedEpoch := f.initial.Snapshot.Epoch + 1
			var continuations, freshReads atomic.Int32
			f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, _ int) (appwire.SessionOperationResponse, error) {
				if err := r.Validate(); err != nil {
					t.Errorf("scripted peer received an invalid session-operation request: %v", err)
					return appwire.SessionOperationResponse{}, err
				}
				if r.Turns != nil {
					if freshReads.Add(1) == 1 {
						return appwire.SessionOperationResponse{}, appwire.TranscriptIndexRebuilding()
					}
					page := appwire.ThreadHistoryTurnsListResponse{
						Snapshot:       &appwire.SnapshotIdentity{Incarnation: repairedIncarnation, Length: f.initial.Snapshot.Snapshot.Length},
						Epoch:          repairedEpoch,
						BootGeneration: f.initial.Snapshot.BootGeneration,
					}
					return appwire.SessionOperationResponse{Turns: &page}, nil
				}
				continuations.Add(1)
				if r.Read.HeldSnapshot == nil || r.Read.HeldSnapshot.Incarnation != repairedIncarnation {
					return appwire.SessionOperationResponse{}, appwire.TranscriptItemCursorStale()
				}
				query := r.Read.AnswerContinuation
				read := *f.initial.Snapshot
				read.Epoch = repairedEpoch
				read.Snapshot = r.Read.HeldSnapshot
				read.Thread.Turns = nil
				read.AnswerContinuation = &appwire.AnswerContinuationVerdict{AncestorTurnID: query.AncestorTurnID, CandidateTurnID: query.CandidateTurnID, Matches: true}
				versioned := appwire.HistoryReadResponse(read)
				return appwire.SessionOperationResponse{Read: &versioned}, nil
			}
			f.start(t)
			f.wait(t)
			completed, ends, interruptions := f.counts(t)
			if completed != 1 || ends != 0 || interruptions != 1 || continuations.Load() != 3 || freshReads.Load() != 2 {
				t.Fatalf("completion=%d end_notices=%d interruptions=%d continuation_calls=%d fresh_reads=%d, want 1/0/1/3/2", completed, ends, interruptions, continuations.Load(), freshReads.Load())
			}
		})
	}
}

// A fresh continuation cut is local to the lookup. A rebuild can queue a
// snapshot at length N while history grows and the fresh read answers N+1; the
// later queued snapshot must not look like a length regression and end a
// healthy watch, especially after a negative verdict (issue #5669 review round
// 2).
func TestManagerWatchContinuationRecoveryFreshCutDoesNotAdvanceStreamWatermark(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{true, false} {
		t.Run(strconv.FormatBool(replay), func(t *testing.T) {
			t.Parallel()
			f := newContinuationRecoveryFixture(t, replay)
			const repairedIncarnation = "history-repaired"
			repairedEpoch := f.initial.Snapshot.Epoch + 1
			olderLength := f.initial.Snapshot.Snapshot.Length
			freshLength := olderLength + 1
			var continuations, freshReads atomic.Int32
			f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, _ int) (appwire.SessionOperationResponse, error) {
				if err := r.Validate(); err != nil {
					t.Errorf("scripted peer received an invalid session-operation request: %v", err)
					return appwire.SessionOperationResponse{}, err
				}
				if r.Turns != nil {
					freshReads.Add(1)
					page := appwire.ThreadHistoryTurnsListResponse{
						Snapshot:       &appwire.SnapshotIdentity{Incarnation: repairedIncarnation, Length: freshLength},
						Epoch:          repairedEpoch,
						BootGeneration: f.initial.Snapshot.BootGeneration,
					}
					return appwire.SessionOperationResponse{Turns: &page}, nil
				}
				continuations.Add(1)
				if r.Read.HeldSnapshot == nil || r.Read.HeldSnapshot.Incarnation != repairedIncarnation {
					return appwire.SessionOperationResponse{}, appwire.TranscriptItemCursorStale()
				}
				matches := true
				if r.Read.HeldSnapshot.Length == freshLength {
					// The verdict against the refreshed cut is negative. The
					// stream watermark must stay at the queued snapshot's length.
					matches = false
				} else if r.Read.HeldSnapshot.Length != olderLength {
					t.Errorf("post-queue continuation held length = %d, want %d", r.Read.HeldSnapshot.Length, olderLength)
				}
				query := r.Read.AnswerContinuation
				read := *f.initial.Snapshot
				read.Epoch = repairedEpoch
				read.Snapshot = r.Read.HeldSnapshot
				read.Thread.Turns = nil
				read.AnswerContinuation = &appwire.AnswerContinuationVerdict{AncestorTurnID: query.AncestorTurnID, CandidateTurnID: query.CandidateTurnID, Matches: matches}
				versioned := appwire.HistoryReadResponse(read)
				return appwire.SessionOperationResponse{Read: &versioned}, nil
			}
			f.start(t)
			queued := *f.initial.Snapshot
			queued.Epoch = repairedEpoch
			queued.Snapshot = &appwire.SnapshotIdentity{Incarnation: repairedIncarnation, Length: olderLength}
			queued.Thread.Turns = nil
			f.updates <- appwire.SessionWatchUpdate{Metadata: f.initial.Metadata, Snapshot: &queued}
			f.updates <- f.terminal
			f.wait(t)
			completed, ends, interruptions := f.counts(t)
			if completed != 1 || ends != 0 || interruptions != 0 || continuations.Load() != 3 || freshReads.Load() != 1 {
				t.Fatalf("completion=%d end_notices=%d interruptions=%d continuation_calls=%d fresh_reads=%d, want 1/0/0/3/1", completed, ends, interruptions, continuations.Load(), freshReads.Load())
			}
		})
	}
}

// Mutation caught: recovery outliving cancellation/clear/replacement, or the
// result of an in-flight old lookup completing the replacement registration.
func TestManagerWatchContinuationRecoveryCancellation(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"cancel", "clear", "replace"} {
		for _, replay := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%v", action, replay), func(t *testing.T) {
				t.Parallel()
				f := newContinuationRecoveryFixture(t, replay)
				entered, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
				f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, n int) (appwire.SessionOperationResponse, error) {
					if n == 1 {
						return appwire.SessionOperationResponse{}, appwire.InternalError(transcriptindex.ErrLockBusy.Error())
					}
					close(entered)
					<-ctx.Done()
					close(cancelled)
					<-release // A late successful peer response must remain harmless.
					return f.verdict(t.Context(), r)
				}
				f.start(t)
				t.Cleanup(func() {
					select {
					case <-release:
					default:
						close(release)
					}
				})
				select {
				case <-entered:
				case <-f.done:
					t.Fatal("consumer ended before recovery")
				case <-t.Context().Done():
					t.Fatal("recovery did not start")
				}
				var replacement string
				var next context.Context
				switch action {
				case "cancel":
					f.root.cancelHubWatch(f.id)
				case "clear":
					result := f.root.reg.ExecuteCall(t.Context(), f.root.currentEnv(), llm.ToolCallData{ID: "clear", Name: "job_watch", Arguments: []byte(fmt.Sprintf(`{"operation":"clear","watch_id":%q}`, f.id))})
					if result.IsError {
						t.Fatalf("clear failed: %+v", result)
					}
				case "replace":
					watch, err := f.root.jobManager.configureHubWatch("local:worker", "instance", "7@worker", "local:manager", []string{"approval"}, true)
					if err != nil {
						t.Fatal(err)
					}
					replacement = watch.WatchID
					var stop context.CancelFunc
					next, stop = context.WithCancel(t.Context())
					if !f.root.installHubWatchSubscription(f.root.jobManager, replacement, stop) {
						t.Fatal("replacement subscription not installed")
					}
					t.Cleanup(func() { f.root.cancelHubWatch(replacement) })
					if next.Err() != nil {
						t.Fatal("replacement was canceled")
					}
				}
				select {
				case <-cancelled:
				case <-t.Context().Done():
					t.Fatal("outstanding recovery call not canceled")
				}
				close(release)
				f.wait(t)
				completed, ends, interruptions := f.counts(t)
				if completed != 0 || ends != 0 || interruptions != 1 || f.peer.calls.Load() != 2 {
					t.Fatalf("completion=%d end_notices=%d interruptions=%d lookups=%d", completed, ends, interruptions, f.peer.calls.Load())
				}
				if action != "cancel" && f.root.jobManager.hubWatchPresent(f.id) {
					t.Fatal("retired old watch remains active")
				}
				if replacement != "" {
					jm := f.root.jobManager
					jm.mu.Lock()
					_, cfg, present := jm.watchConfigByIDLocked(replacement)
					untouched := present && !cfg.hubTurnBound && cfg.hubTurnID == "" && !cfg.hubSuspended && len(cfg.hubSeen) == 0 && !cfg.rejectingDelivery
					jm.mu.Unlock()
					if !untouched || next.Err() != nil {
						t.Fatal("old consumer mutated or canceled replacement")
					}
				}
			})
		}
	}
}

// Mutation caught: dropping pending sends on suspension or clearing the entry
// dedup map while retrying a snapshot that also replays an earlier question.
func TestManagerWatchContinuationRecoveryPendingDedup(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{true, false} {
		t.Run(strconv.FormatBool(replay), func(t *testing.T) {
			t.Parallel()
			f := newContinuationRecoveryFixture(t, replay)
			question := f.initial.Metadata
			question.EntryID, question.CausalKnown = "question:A", true
			if err := f.root.jobManager.onHubObservation(f.id, appwire.SessionWatchUpdate{Event: "question", Metadata: question}); err != nil {
				t.Fatal(err)
			}
			before := loadWatchSendRecord(t, f.root.jobManager)
			if len(before.Pending) != 1 {
				t.Fatalf("expected one pending question, got %d", len(before.Pending))
			}
			f.initial.Snapshot.Thread.Evener.AskPending = true
			f.peer.invoke = func(ctx context.Context, r appwire.SessionOperationRequest, n int) (appwire.SessionOperationResponse, error) {
				if n == 1 {
					return appwire.SessionOperationResponse{}, appwire.InternalError(transcriptindex.ErrLockBusy.Error())
				}
				return f.verdict(ctx, r)
			}
			f.start(t)
			f.wait(t)
			if err := f.root.jobManager.onHubObservation(f.id, f.terminal); err != nil {
				t.Fatal(err)
			}
			after := loadWatchSendRecord(t, f.root.jobManager)
			for key, pending := range before.Pending {
				if got := after.Pending[key]; got == nil || got.DeliveryID != pending.DeliveryID || got.Key != pending.Key {
					t.Fatalf("pending question identity lost: before=%+v after=%+v", pending, got)
				}
			}
			completed, ends, interruptions := f.counts(t)
			if completed != 1 || ends != 0 || interruptions != 1 || len(after.Pending) != 3 {
				t.Fatalf("completion=%d end_notices=%d interruptions=%d pending=%d", completed, ends, interruptions, len(after.Pending))
			}
		})
	}
}

// hubPayloadWatch configures a hub watch for selected events and returns its
// id. It leaves the initial snapshot to the caller so each test seeds the
// status baseline it wants previous_status to start from.
func hubPayloadWatch(t *testing.T, selected []string) (*jobManager, string) {
	t.Helper()
	jm := newTestJM(t)
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", selected, false)
	if err != nil {
		t.Fatal(err)
	}
	return jm, watch.WatchID
}

func hubMetadata(entryID string) appwire.SessionObservationMetadata {
	return appwire.SessionObservationMetadata{
		Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker",
		EntryID: entryID, CausalKnown: true,
	}
}

func hubSnapshot(evener appwire.EvenerThread, status appwire.ThreadStatus) appwire.SessionWatchUpdate {
	evener.Ref, evener.InstanceID = "local:worker", "worker-instance"
	return appwire.SessionWatchUpdate{
		Snapshot: &appwire.ThreadReadResponse{
			BootGeneration: "7@worker",
			Thread:         appwire.Thread{Status: status, Evener: evener},
		},
		Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker"},
	}
}

func hubNotification(entryID, method string, params any) appwire.SessionWatchUpdate {
	raw, err := json.Marshal(params)
	if err != nil {
		panic(err)
	}
	return appwire.SessionWatchUpdate{
		Event:        hubEventForMethod(method),
		Notification: &appwire.Notification{Method: method, Params: raw},
		Metadata:     hubMetadata(entryID),
	}
}

func hubEventForMethod(method string) string {
	switch method {
	case appwire.NotifyThreadStatusChanged:
		return "status"
	case appwire.NotifyThreadClosed:
		return "status"
	case appwire.NotifyEvenerSandboxEscalationRequested:
		return "approval"
	}
	return ""
}

// watchFrameEventFields parses the indented fields of a frame's event block so
// a test asserts structured values instead of whole-frame prose. A continuation
// line of an indented field is folded back into that field's value.
func watchFrameEventFields(t *testing.T, frame string) map[string]string {
	t.Helper()
	fields := map[string]string{}
	inEvent := false
	last := ""
	for line := range strings.SplitSeq(frame, "\n") {
		switch {
		case line == "event:":
			inEvent, last = true, ""
		case !inEvent:
		case strings.HasPrefix(line, "    ") && last != "":
			fields[last] += "\n" + strings.TrimPrefix(line, "    ")
		case strings.HasPrefix(line, "  "):
			field := strings.TrimPrefix(line, "  ")
			name, value, ok := strings.Cut(field, ": ")
			if !ok && strings.HasSuffix(field, ":") {
				// A header whose value is a list on the following lines.
				name, value = strings.TrimSuffix(field, ":"), ""
			} else if !ok {
				t.Fatalf("event field %q is not name: value in frame:\n%s", line, frame)
			}
			fields[name], last = value, name
		default:
			inEvent, last = false, ""
		}
	}
	return fields
}

// watchFrameList reads a list-valued event field into its entries, so a test
// asserts each entry's boundary rather than splitting on a separator.
func watchFrameList(t *testing.T, fields map[string]string, name string) []string {
	t.Helper()
	var entries []string
	for line := range strings.SplitSeq(fields[name], "\n") {
		if entry, ok := strings.CutPrefix(line, "- "); ok {
			entries = append(entries, entry)
		}
	}
	return entries
}

func lastHubFrame(t *testing.T, jm *jobManager, id string) string {
	t.Helper()
	frames := hubWatchPendingSends(t, jm, id)
	if len(frames) == 0 {
		t.Fatalf("watch %s delivered no frame", id)
	}
	return frames[len(frames)-1].Frame
}

// TestHubWatchStatusFrameCarriesTransition pins that a live status change tells
// the Manager what changed: the new status, the one it replaces, the active
// flags, and the turn-level state the frame used to omit entirely.
func TestHubWatchStatusFrameCarriesTransition(t *testing.T) {
	t.Parallel()
	jm, id := hubPayloadWatch(t, []string{"status"})
	if err := jm.onHubObservation(id, hubSnapshot(appwire.EvenerThread{}, appwire.ThreadStatus{Type: "idle"})); err != nil {
		t.Fatal(err)
	}
	failed, askPending, askClear := 2, true, false
	if err := jm.onHubObservation(id, hubNotification("status-1", appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
		ThreadID: "worker", Ref: "local:worker",
		Status:          appwire.ThreadStatus{Type: "active", ActiveFlags: []string{"model", "tool"}},
		FailedToolCalls: &failed, AskPending: &askPending, ActiveTurnID: "turn-1",
	})); err != nil {
		t.Fatal(err)
	}
	fields := watchFrameEventFields(t, lastHubFrame(t, jm, id))
	for name, want := range map[string]string{
		"kind": "status", "status": "active", "previous_status": "idle",
		"active_flags": "model, tool", "ask_pending": "true", "failed_tool_calls": "2",
		"active_turn_id": "turn-1",
	} {
		if got := fields[name]; got != want {
			t.Fatalf("status frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
		}
	}

	// The tracked status advances, so the next transition names this one and
	// the ended turn it reports.
	zero := 0
	if err := jm.onHubObservation(id, hubNotification("status-2", appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
		ThreadID: "worker", Ref: "local:worker",
		Status:          appwire.ThreadStatus{Type: "idle"},
		FailedToolCalls: &zero, AskPending: &askClear, EndedTurnID: "turn-1",
	})); err != nil {
		t.Fatal(err)
	}
	fields = watchFrameEventFields(t, lastHubFrame(t, jm, id))
	for name, want := range map[string]string{
		"kind": "status", "status": "idle", "previous_status": "active",
		"ask_pending": "false", "failed_tool_calls": "0", "ended_turn_id": "turn-1",
	} {
		if got := fields[name]; got != want {
			t.Fatalf("second status frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
		}
	}
}

func TestHubWatchClosedFrameCarriesStatusAndMethod(t *testing.T) {
	t.Parallel()
	t.Run("close names the status it ended", func(t *testing.T) {
		t.Parallel()
		jm, id := hubPayloadWatch(t, []string{"status"})
		if err := jm.onHubObservation(id, hubSnapshot(appwire.EvenerThread{}, appwire.ThreadStatus{Type: "active"})); err != nil {
			t.Fatal(err)
		}
		if err := jm.onHubObservation(id, hubNotification("closed-1", appwire.NotifyThreadClosed, appwire.ThreadClosedParams{ThreadID: "worker", Ref: "local:worker"})); err != nil {
			t.Fatal(err)
		}
		fields := watchFrameEventFields(t, lastHubFrame(t, jm, id))
		for name, want := range map[string]string{
			"kind": "status", "status": "closed", "previous_status": "active", "method": appwire.NotifyThreadClosed,
		} {
			if got := fields[name]; got != want {
				t.Fatalf("closed frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
			}
		}
	})
	// On shutdown the daemon emits thread/status/changed(closed) immediately
	// before thread/closed. The pair is one transition: a throttled status half
	// must not turn the delivered close into a closed-to-closed frame.
	t.Run("every-Nth shutdown sequence keeps the pre-close status", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		watch, err := jm.configureHubWatchContext(context.Background(), "local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, false, "", 2)
		if err != nil {
			t.Fatal(err)
		}
		id := watch.WatchID
		if err := jm.onHubObservation(id, hubSnapshot(appwire.EvenerThread{}, appwire.ThreadStatus{Type: appwire.ThreadStatusIdle})); err != nil {
			t.Fatal(err)
		}
		if err := jm.onHubObservation(id, hubNotification("status-closed", appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
			ThreadID: "worker", Ref: "local:worker", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
		})); err != nil {
			t.Fatal(err)
		}
		if err := jm.onHubObservation(id, hubNotification("closed-1", appwire.NotifyThreadClosed, appwire.ThreadClosedParams{ThreadID: "worker", Ref: "local:worker"})); err != nil {
			t.Fatal(err)
		}
		sends := hubWatchPendingSends(t, jm, id)
		if len(sends) != 1 {
			t.Fatalf("delivered %d frames, want 1: the every-Nth status half must be throttled", len(sends))
		}
		fields := watchFrameEventFields(t, sends[0].Frame)
		for name, want := range map[string]string{
			"kind": "status", "status": appwire.ThreadStatusClosed, "previous_status": appwire.ThreadStatusIdle, "method": appwire.NotifyThreadClosed,
		} {
			if got := fields[name]; got != want {
				t.Fatalf("closed frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
			}
		}
	})
}

// TestHubWatchQuestionFrameCarriesSnapshotQuestion pins that a question
// observation the watcher replays from a snapshot tells the Manager what was
// asked, so the wake does not force a full session read.
func TestHubWatchQuestionFrameCarriesSnapshotQuestion(t *testing.T) {
	t.Parallel()
	t.Run("running ask names its active turn", func(t *testing.T) {
		t.Parallel()
		jm, id := hubPayloadWatch(t, []string{"question"})
		if err := jm.onHubObservation(id, hubSnapshot(appwire.EvenerThread{
			ActiveTurnID: "turn-q", AskPending: true,
			PendingQuestion: &appwire.PendingQuestion{
				Question: "Ship it?\nReally?",
				// One label carries the separator the old join used, so a
				// comma-joined frame would read as three choices.
				Options: []string{"Deploy, then monitor", "Wait"},
				Count:   2,
			},
		}, appwire.ThreadStatus{Type: "awaiting"})); err != nil {
			t.Fatal(err)
		}
		frame := lastHubFrame(t, jm, id)
		fields := watchFrameEventFields(t, frame)
		for name, want := range map[string]string{
			"kind": "question", "question": "Ship it?\nReally?",
			"count": "2", "active_turn_id": "turn-q", "status": "awaiting",
		} {
			if got := fields[name]; got != want {
				t.Fatalf("question frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
			}
		}
		if got, want := watchFrameList(t, fields, "options"), []string{"Deploy, then monitor", "Wait"}; !slices.Equal(got, want) {
			t.Fatalf("question frame options = %q, want %q (frame fields %v)", got, want, fields)
		}
		if got := len([]rune(frame)); got > watch.FrameMaxChars {
			t.Fatalf("question frame is %d runes, over the %d-rune cap", got, watch.FrameMaxChars)
		}
	})
	// A settled ask has no active turn in the snapshot: the question's own turn
	// is the ended turn the daemon reports live, and the frame must still name
	// the turn the Manager has to read to answer.
	t.Run("settled ask names the question's turn", func(t *testing.T) {
		t.Parallel()
		jm, id := hubPayloadWatch(t, []string{"question"})
		if err := jm.onHubObservation(id, hubSnapshot(appwire.EvenerThread{
			AskPending: true,
			PendingQuestion: &appwire.PendingQuestion{
				Question: "Ship it?",
				Count:    1,
				TurnID:   "turn-ask",
			},
		}, appwire.ThreadStatus{Type: "awaiting"})); err != nil {
			t.Fatal(err)
		}
		fields := watchFrameEventFields(t, lastHubFrame(t, jm, id))
		for name, want := range map[string]string{
			"kind": "question", "question": "Ship it?", "count": "1",
			"status": "awaiting", "ended_turn_id": "turn-ask",
		} {
			if got := fields[name]; got != want {
				t.Fatalf("settled question frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
			}
		}
		if got := fields["active_turn_id"]; got != "" {
			t.Fatalf("settled question frame active_turn_id = %q, want none", got)
		}
	})
}

func TestHubWatchQuestionFrameBoundsQuestionText(t *testing.T) {
	t.Parallel()
	jm, id := hubPayloadWatch(t, []string{"question"})
	if err := jm.onHubObservation(id, hubSnapshot(appwire.EvenerThread{
		ActiveTurnID: "turn-q", AskPending: true,
		PendingQuestion: &appwire.PendingQuestion{Question: strings.Repeat("q", 5000), Count: 1},
	}, appwire.ThreadStatus{Type: "awaiting"})); err != nil {
		t.Fatal(err)
	}
	frame := lastHubFrame(t, jm, id)
	fields := watchFrameEventFields(t, frame)
	question := fields["question"]
	// 1200 is a loose upper bound: it proves the field is cut well below the
	// 4096-rune frame cap without pinning the exact per-field bound here.
	if len([]rune(question)) > 1200 {
		t.Fatalf("question field is %d runes, over its per-field bound", len([]rune(question)))
	}
	if !strings.HasSuffix(question, "truncated]") {
		t.Fatalf("a bounded question does not say it was truncated: %q", question)
	}
	if got := len([]rune(frame)); got > watch.FrameMaxChars {
		t.Fatalf("question frame is %d runes, over the %d-rune cap", got, watch.FrameMaxChars)
	}
}

// TestHubWatchLiveQuestionFrameCarriesTurnContext pins the fallback for a live
// ask: the hub notification carries no question text, so the frame must at
// least name the status and turn it belongs to.
func TestHubWatchLiveQuestionFrameCarriesTurnContext(t *testing.T) {
	t.Parallel()
	askPending := true
	t.Run("active ask names the running turn", func(t *testing.T) {
		t.Parallel()
		jm, id := hubPayloadWatch(t, []string{"question"})
		update := hubNotification("question-1", appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
			ThreadID: "worker", Ref: "local:worker",
			Status: appwire.ThreadStatus{Type: "awaiting"}, AskPending: &askPending, ActiveTurnID: "turn-live",
		})
		// The hub sends one status-changed notification and labels the derived
		// question observation itself.
		update.Event = "question"
		if err := jm.onHubObservation(id, update); err != nil {
			t.Fatal(err)
		}
		fields := watchFrameEventFields(t, lastHubFrame(t, jm, id))
		for name, want := range map[string]string{
			"kind": "question", "status": "awaiting", "active_turn_id": "turn-live",
		} {
			if got := fields[name]; got != want {
				t.Fatalf("live question frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
			}
		}
		if got := fields["ended_turn_id"]; got != "" {
			t.Fatalf("live active question frame ended_turn_id = %q, want none", got)
		}
	})
	// A turn that ends on ask_user settles into awaiting with the active turn
	// cleared, so the ask is identified only by the turn the daemon ended.
	t.Run("settled ask names the ended turn", func(t *testing.T) {
		t.Parallel()
		jm, id := hubPayloadWatch(t, []string{"question"})
		update := hubNotification("question-1", appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
			ThreadID: "worker", Ref: "local:worker",
			Status: appwire.ThreadStatus{Type: "awaiting"}, AskPending: &askPending,
			EndedTurnID: "turn-ask",
		})
		update.Event = "question"
		if err := jm.onHubObservation(id, update); err != nil {
			t.Fatal(err)
		}
		fields := watchFrameEventFields(t, lastHubFrame(t, jm, id))
		for name, want := range map[string]string{
			"kind": "question", "status": "awaiting", "ended_turn_id": "turn-ask",
		} {
			if got := fields[name]; got != want {
				t.Fatalf("settled question frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
			}
		}
		if got := fields["active_turn_id"]; got != "" {
			t.Fatalf("settled question frame active_turn_id = %q, want none", got)
		}
	})
}

// TestHubWatchApprovalFrameCarriesEscalation pins that both the snapshot
// surface-on-entry and the live request deliver the card's identity and the
// redacted fields a human needs to decide.
func TestHubWatchApprovalFrameCarriesEscalation(t *testing.T) {
	t.Parallel()
	jm, id := hubPayloadWatch(t, []string{"approval"})
	if err := jm.onHubObservation(id, hubSnapshot(appwire.EvenerThread{
		PendingEscalations: []appwire.SandboxEscalationRequested{{
			ThreadID: "worker", Ref: "local:worker", EscalationID: "esc-snapshot",
			Mode: "workspace-write", Tool: "write_file", Kind: "write",
			DeniedPath: "/outside/file", RequestedPath: "/tmp/link",
		}},
	}, appwire.ThreadStatus{Type: "awaiting"})); err != nil {
		t.Fatal(err)
	}
	fields := watchFrameEventFields(t, lastHubFrame(t, jm, id))
	for name, want := range map[string]string{
		"kind": "approval", "escalation_id": "esc-snapshot", "tool": "write_file",
		"kind_detail": "write", "mode": "workspace-write", "path": "/outside/file",
		"requested_path": "/tmp/link",
	} {
		if got := fields[name]; got != want {
			t.Fatalf("snapshot approval frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
		}
	}

	if err := jm.onHubObservation(id, hubNotification("approval-1", appwire.NotifyEvenerSandboxEscalationRequested, appwire.SandboxEscalationRequested{
		ThreadID: "worker", Ref: "local:worker", EscalationID: "esc-live",
		Mode: "workspace-write", Tool: "edit_file", Kind: "write", DeniedPath: "/outside/other",
	})); err != nil {
		t.Fatal(err)
	}
	fields = watchFrameEventFields(t, lastHubFrame(t, jm, id))
	for name, want := range map[string]string{
		"kind": "approval", "escalation_id": "esc-live", "tool": "edit_file", "path": "/outside/other",
	} {
		if got := fields[name]; got != want {
			t.Fatalf("live approval frame %s = %q, want %q (frame fields %v)", name, got, want, fields)
		}
	}
	if _, has := fields["requested_path"]; has {
		t.Fatalf("an escalation without a requested path renders one: %v", fields)
	}
}

// TestHubWatchObservationDegradesWithoutNotification pins the older-peer and
// malformed-notification cases: the frame still names the event kind, omits
// what it cannot know, and raises no error.
func TestHubWatchObservationDegradesWithoutNotification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		entry string
		raw   string
	}{
		{"no notification", "status-none", ""},
		{"malformed params", "status-bad", "{not-json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm, id := hubPayloadWatch(t, []string{"status"})
			update := appwire.SessionWatchUpdate{Event: "status", Metadata: hubMetadata(tc.entry)}
			if tc.raw != "" {
				update.Notification = &appwire.Notification{Method: appwire.NotifyThreadStatusChanged, Params: json.RawMessage(tc.raw)}
			}
			if err := jm.onHubObservation(id, update); err != nil {
				t.Fatal(err)
			}
			frame := lastHubFrame(t, jm, id)
			fields := watchFrameEventFields(t, frame)
			if got := fields["kind"]; got != "status" {
				t.Fatalf("degraded frame kind = %q, want the event kind named (fields %v)", got, fields)
			}
			if _, has := fields["status"]; has {
				t.Fatalf("degraded frame invents a status it cannot know: %v", fields)
			}
		})
	}
}
