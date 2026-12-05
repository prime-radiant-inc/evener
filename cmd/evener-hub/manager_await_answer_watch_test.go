package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

type awaitAnswerPagingProvider struct {
	mu      sync.Mutex
	worker  string
	manager string
	wStep   int
	mStep   int
	target  string
}

func (*awaitAnswerPagingProvider) Name() string { return "openai" }
func (*awaitAnswerPagingProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (p *awaitAnswerPagingProvider) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	if req.SessionID == "" {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "title"}}}}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.SessionID == p.worker {
		p.wStep++
		if p.wStep == 1 {
			return activityRelayTool("communicate", map[string]any{
				"message": "Confirm the database choice",
				"next":    schema.CommunicateNextSendAndAwaitAnswer,
			}), nil
		}
		return activityRelayTool("communicate", map[string]any{
			"message": "Configured postgres",
			"next":    schema.CommunicateNextSendAndEndTurn,
		}), nil
	}
	if req.SessionID == p.manager {
		p.mStep++
		if p.mStep == 1 {
			return activityRelayTool("job_watch", map[string]any{
				"operation": "create",
				"hub": map[string]any{
					"ref":        p.target,
					"events":     []string{"communicate"},
					"completion": true,
				},
			}), nil
		}
		return activityRelayTool("communicate", map[string]any{
			"message": "watching",
			"next":    schema.CommunicateNextSendAndEndTurn,
		}), nil
	}
	return llm.Response{}, fmt.Errorf("unexpected session %q", req.SessionID)
}

// TestManagerLateCompletionWatchSettlesAfterQuietWakesPushAwaitAnswerPastWindow
// reproduces #8364 through real sessions, real daemon thread/read, real hub
// observation Watch, and real AnswerContinuation: >40 quiet background wakes
// push the paused send_and_await_answer turn out of the initial 40-item
// snapshot page before the Manager registers a fresh completion watch.
func TestManagerLateCompletionWatchSettlesAfterQuietWakesPushAwaitAnswerPastWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "project-await-paging-0000000000")
	workDir, runDir := t.TempDir(), t.TempDir()
	script := &awaitAnswerPagingProvider{}
	llmClient := llm.NewClient()
	llmClient.Register(script)

	workerCfg := agent.SessionConfig{
		StateDir:      stateDir,
		Sandbox:       "off",
		AgentsDocPath: filepath.Join(workDir, "absent-AGENTS.md"),
	}
	worker, err := agent.NewSession(llmClient, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), workerCfg)
	if err != nil {
		t.Fatal(err)
	}
	workerID := worker.ID()
	script.worker = workerID

	// Turn A pauses with send_and_await_answer.
	if _, err := worker.ProcessInput(ctx, "start task", nil); err != nil {
		t.Fatal(err)
	}
	if !worker.AwaitingAnswer() {
		t.Fatal("worker did not enter awaitingAnswer after send_and_await_answer")
	}
	pausedTurnID := worker.LatestExecutionTurnID()
	if pausedTurnID == "" {
		t.Fatal("worker recorded no paused execution turn ID")
	}
	workerMeta := worker.Meta()
	transcriptPath := worker.TranscriptPath()
	worker.Close()

	// Append 45 quiet notification wakes so Turn A falls past the 40-item page.
	writer, err := transcript.OpenWriter(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	quietState, err := json.Marshal(schema.CommunicateToolState{
		Accepted:  &yes,
		EndTurn:   &yes,
		Quiet:     &yes,
		QuietNote: "background tick",
	})
	if err != nil {
		t.Fatal(err)
	}
	const quietWakeCount = appwire.TranscriptItemPageLimit + 5
	lastWakeTurnID := ""
	for i := 1; i <= quietWakeCount; i++ {
		turnID := fmt.Sprintf("wake-%02d", i)
		callID := fmt.Sprintf("quiet-%02d", i)
		lastWakeTurnID = turnID
		for _, entry := range []schema.Turn{
			{
				Format:       schema.TurnFormatIdentity,
				TurnID:       turnID,
				TurnKind:     schema.TurnSpanExecution,
				Kind:         schema.TurnSteering,
				SteeringKind: events.SteeringKindNotification,
				Message:      llm.User(fmt.Sprintf("tick %d", i)),
			},
			{
				Format:  schema.TurnFormatIdentity,
				TurnID:  turnID,
				RoundID: "r1",
				Kind:    schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID:        callID,
							Name:      "communicate",
							Arguments: json.RawMessage(`{"message":"background tick","next":"log_quietly_and_end_turn"}`),
						},
					}},
				},
			},
			{
				Format:  schema.TurnFormatIdentity,
				TurnID:  turnID,
				RoundID: "r1",
				Kind:    schema.TurnToolResults,
				Message: llm.Message{
					Role: llm.RoleTool,
					Content: []llm.ContentPart{{
						Kind: llm.ContentToolResult,
						ToolResult: &llm.ToolResultData{
							ToolCallID: callID,
							Name:       "communicate",
							Content:    `{"accepted":true,"quiet":true}`,
							ToolState:  quietState,
						},
					}},
				},
			},
			{
				Format:     schema.TurnFormatIdentity,
				TurnID:     turnID,
				Kind:       schema.TurnCompletion,
				Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted},
			},
		} {
			if _, err := writer.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	// Restore the worker from the real durable transcript.
	worker, err = agent.RestoreSessionFromMetaWithConfig(
		llmClient,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir),
		workerMeta,
		agent.RestoreSessionConfig{
			StateDir:      stateDir,
			AgentsDocPath: filepath.Join(workDir, "absent-AGENTS.md"),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.Close)
	if !worker.AwaitingAnswer() {
		t.Fatal("restored worker lost awaitingAnswer after 45 quiet wakes")
	}

	workerRef := "local:" + workerID
	workerDaemon := daemonserver.NewServer(daemonserver.ServerConfig{})
	t.Cleanup(workerDaemon.Close)
	t.Cleanup(func() { _ = workerDaemon.AppServer().Shutdown(context.Background()) })
	prepared, err := daemonserver.PrepareAppIdentityForRef("local", workerID, workerRef, worker.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	gen, err := schema.NextBootGeneration(stateDir, workerID, 0)
	if err != nil {
		t.Fatal(err)
	}
	workerDaemon.WireTranscriptHistory(worker)
	workerDaemon.SetSessionTools(func() *agent.Session { return worker })
	workerDaemon.ReplaceAppIdentity(prepared.WithRecordedLength(worker.TranscriptRecordedLength()).WithBootGeneration(appwire.BootGeneration(gen)), nil)
	seedDaemonStatus(workerDaemon, daemonserver.StatusInfo{SessionID: workerID, State: "awaiting", WorkingDir: workDir})
	workerDaemon.SetThreadEnvelopeSource(descendantWatchEnvelope{sessionTaskEnvelopeSource{sess: worker}})
	workerDaemon.RefreshThreadEnvelope()
	worker.ConsumeEventsLossless(func(event events.SessionEvent) {
		daemonserver.BridgeEvent(workerDaemon, event, nil)
	}, func() {})

	workerHTTP := httptest.NewServer(http.HandlerFunc(workerDaemon.AppServer().ServeWebSocket))
	t.Cleanup(workerHTTP.Close)

	manager, err := agent.NewSession(llmClient, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{
		StateDir:      stateDir,
		Manager:       true,
		Sandbox:       "off",
		AgentsDocPath: filepath.Join(workDir, "absent-AGENTS.md"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	managerID := manager.ID()
	script.manager = managerID
	script.target = workerRef

	workerEntry := rendezvous.Entry{
		PID: os.Getpid(), Protocol: appwire.ProtocolVersion, Endpoint: workerHTTP.URL,
		SourceID: "local", ThreadID: workerID, SessionID: workerID, InstanceID: workerID,
		WorkspaceRef: workerRef, WorkingDir: workDir, StateDir: stateDir,
	}
	managerEntry := rendezvous.Entry{
		PID: os.Getpid(), Protocol: appwire.ProtocolVersion, Endpoint: workerHTTP.URL,
		SourceID: "local", ThreadID: managerID, SessionID: managerID, InstanceID: managerID,
		WorkspaceRef: "local:" + managerID, WorkingDir: workDir, StateDir: stateDir,
	}
	if _, err := rendezvous.Write(runDir, workerEntry); err != nil {
		t.Fatal(err)
	}
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	if err := roster.RefreshAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{
			{Entry: workerEntry, SessionID: workerID},
			{Entry: managerEntry, SessionID: managerID, Manager: true},
		}
	}, workerHTTP.Client())
	configureObservationTargetSessionTools(workerDaemon, source)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{
		StateDir:    stateDir,
		RunDir:      runDir,
		Past:        closeOnCleanup(t, hubcore.NewPastIndex(stateDir)),
		Roster:      roster,
		ResumeLocks: hubcore.NewResumeLocks(),
	})
	hubServer := newHubAppServer(cfg, sources)
	t.Cleanup(func() { _ = hubServer.Shutdown(context.Background()) })
	owner := &sessionOperations{cfg: cfg, sources: sources, server: hubServer, relays: newHubRelay(hubServer, cfg, sources)}
	bound := &boundSessionOperations{
		owner:   owner,
		local:   source,
		binding: appwire.SessionBinding{Ref: "local:" + managerID, InstanceID: managerID, BindingID: "late-watch-binding"},
	}

	// Prove the initial 40-item Watch snapshot genuinely omits Turn A.
	probeUpdates, err := bound.Watch(ctx, appwire.SessionWatchRequest{Ref: workerRef, Events: []string{"communicate"}, Completion: true})
	if err != nil {
		t.Fatal(err)
	}
	var initial appwire.SessionWatchUpdate
	select {
	case initial = <-probeUpdates:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if initial.Snapshot == nil {
		t.Fatal("initial Watch update carried no snapshot")
	}
	if !initial.Snapshot.Thread.Evener.AwaitingAnswer {
		t.Fatalf("initial snapshot AwaitingAnswer = false, want true")
	}
	if got := initial.Snapshot.Thread.Evener.AwaitingAnswerTurnID; got != pausedTurnID {
		t.Fatalf("initial snapshot AwaitingAnswerTurnID = %q, want %q", got, pausedTurnID)
	}
	if initial.Snapshot.LatestExecutionTurnID != lastWakeTurnID {
		t.Fatalf("initial snapshot LatestExecutionTurnID = %q, want %q", initial.Snapshot.LatestExecutionTurnID, lastWakeTurnID)
	}
	for _, turn := range initial.Snapshot.Thread.Turns {
		if turn.ID == pausedTurnID {
			t.Fatalf("fixture setup invalid: paused turn %q still appeared inside the initial 40-item snapshot", pausedTurnID)
		}
	}

	// Register the real Manager completion watch now that Turn A is past the window.
	manager.SetHubClient(bound)
	woke := make(chan struct{}, 8)
	manager.SetNotifyFunc(func() {
		select {
		case woke <- struct{}{}:
		default:
		}
	})
	if _, err := manager.ProcessInput(ctx, "watch worker", nil); err != nil {
		t.Fatal(err)
	}
	armedBefore, err := manager.ListActivityWatches(ctx, appwire.SessionActivityListParams{Ref: "local:" + managerID})
	if err != nil {
		t.Fatal(err)
	}
	if len(armedBefore.Watches) != 1 || armedBefore.Watches[0].State != appwire.SessionWatchStateArmed {
		t.Fatalf("expected 1 armed completion watch before reply, got %+v", armedBefore.Watches)
	}
	watchID := armedBefore.Watches[0].Watch.ID

	// Human replies to the paused worker; worker delivers send_and_end_turn.
	if _, err := worker.ProcessInput(ctx, "use postgres", nil); err != nil {
		t.Fatal(err)
	}
	if worker.AwaitingAnswer() {
		t.Fatal("worker still awaitingAnswer after finishing the reply")
	}

	// The late-registered completion watch must complete cleanly (not end with
	// an observation error) and wake the Manager.
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		page, err := manager.ListActivityWatches(ctx, appwire.SessionActivityListParams{Ref: "local:" + managerID})
		if err != nil {
			t.Fatal(err)
		}
		if acceptanceWatchCompleted(page, watchID) {
			select {
			case <-woke:
			case <-deadline.C:
				t.Fatal("late completion watch completed without waking the Manager")
			}
			return
		}
		for _, row := range page.Watches {
			if row.Watch.ID == watchID && row.State == appwire.SessionWatchStateEnded {
				t.Fatalf("late completion watch %q ended without completing: endReason=%q active=%v", watchID, row.Watch.EndReason, row.Watch.Active)
			}
		}
		select {
		case <-deadline.C:
			t.Fatalf("late completion watch %q did not complete after reply to paused turn %q finished (watches=%+v)", watchID, pausedTurnID, page.Watches)
		case <-ticker.C:
		}
	}
}
