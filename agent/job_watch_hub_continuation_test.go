package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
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
	root := newMessagingRoot(t, newMessagingAdapter(), func(c *SessionConfig) { c.Manager = true })
	jm := root.jobManager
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
