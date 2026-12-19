package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/server"
)

// The vendor sends a large turn, then answers an ordinary prompt on the same pipes.
func TestACPObservationPeer(t *testing.T) {
	if os.Args[len(os.Args)-1] != "observation-peer" {
		return
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	send := func(frame map[string]any) {
		frame["jsonrpc"] = "2.0"
		if err := out.Encode(frame); err != nil {
			os.Exit(2)
		}
	}
	update := func(u acp.SessionUpdate) {
		send(map[string]any{"method": "session/update", "params": acp.SessionNotification{SessionId: "vendor", Update: u}})
	}
	for {
		var request struct {
			ID     json.RawMessage
			Method string
			Params json.RawMessage
		}
		if err := in.Decode(&request); err != nil {
			os.Exit(0)
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}
		case "session/new":
			result = acp.NewSessionResponse{SessionId: "vendor"}
		case "session/prompt":
			var prompt acp.PromptRequest
			if json.Unmarshal(request.Params, &prompt) != nil || len(prompt.Prompt) != 1 || prompt.Prompt[0].Text == nil {
				os.Exit(3)
			}
			text := prompt.Prompt[0].Text.Text
			if text == "signed-out" {
				send(map[string]any{"id": request.ID, "error": map[string]any{"code": -32000, "message": "vendor private data"}})
				continue
			}
			if text == "large" {
				payload := strings.Repeat("界", 100000)
				update(acp.UpdateAgentMessageText(payload))
				update(acp.StartToolCall("large", "read", acp.WithStartStatus(acp.ToolCallStatusCompleted), acp.WithStartRawOutput(payload)))
				for i := range 129 {
					update(acp.StartToolCall(acp.ToolCallId(strconv.Itoa(i)), "read", acp.WithStartStatus(acp.ToolCallStatusCompleted)))
				}
			}
			update(acp.UpdateAgentMessageText("echo:" + text))
			result = acp.PromptResponse{StopReason: acp.StopReasonEndTurn}
			if text == "final" {
				send(map[string]any{"id": request.ID, "result": result})
				testwait.Until(t, "release peer after confirmed answer", func() bool {
					_, err := os.Stat("exit")
					return err == nil
				})
				os.Exit(0)
			}
		default:
			os.Exit(4)
		}
		send(map[string]any{"id": request.ID, "result": result})
	}
}

func observationWorker(t *testing.T) (*acpWorker, acpprofile.Profile, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	t.Cleanup(cancel)
	id, cwd, state := identifier.MustNewSessionID(), t.TempDir(), t.TempDir()
	store, err := acpbridge.Open(state, id, "fixture", cwd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := server.NewServer(server.ServerConfig{ACPHarness: "fixture", StateDir: state})
	t.Cleanup(srv.Close)
	w := &acpWorker{ctx: ctx, id: id, stateDir: state, store: store}
	w.srv.Store(srv)
	profile := acpprofile.Profile{ID: "fixture", Command: os.Args[0]}
	w.turnObservation = profile.TurnObservation(state)
	cmd := exec.Command(os.Args[0], "-test.run=^TestACPObservationPeer$", "--", "observation-peer")
	cmd.Dir = cwd
	cmd.Env = []string{}
	// A peer that exits on its own is diagnosed against this binding.
	w.launch = acplaunch.Input{Root: state, ID: profile.ID, Profile: profile, Resolved: true, Env: cmd.Env, Launcher: acpdiag.LauncherSession, WorkingDir: cwd}
	w.serveDiag = t.Output()
	w.child, err = acpclient.Open(ctx, cmd, cwd, "", nil, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	return w, profile, cwd
}

func TestServeACPWireConversationObservationProgress(t *testing.T) {
	w, profile, _ := observationWorker(t)
	store, state := w.store, w.stateDir
	var lastText string
	store.SetHistoryHooks(func(r transcript.Record) {
		if r.Turn.Kind == schema.TurnAssistant {
			lastText = r.Turn.Message.Text()
		}
	}, nil)
	for _, text := range []string{"large", "signed-out", "ordinary"} {
		turn, err := w.start(appwire.TurnStartParams{ClientMutationID: text, Input: []appwire.InputItem{{Type: "text", Text: text}}})
		if err != nil {
			t.Fatal(err)
		}
		w.wg.Wait()
		r, ok := store.Lookup(text)
		if got := profile.TurnObservation(state).LoginRequired(); got != (text == "signed-out") {
			t.Fatalf("after %s: login required = %t", text, got)
		}
		if text == "signed-out" {
			if !ok || r.Status != acpbridge.StatusFailed || r.TurnID != turn.Turn.ID {
				t.Fatalf("refused turn: %+v", r)
			}
			changed := profile
			changed.Args = []string{"different-account"}
			if changed.TurnObservation(state).LoginRequired() {
				t.Fatal("refusal leaked to changed profile")
			}
			continue
		}
		if !ok || r.Status != acpbridge.StatusCompleted || r.TurnID != turn.Turn.ID || lastText != "echo:"+text {
			t.Fatalf("prompt %s: receipt %+v, saved %d text bytes", text, r, len(lastText))
		}
	}
}

func TestACPConfirmedTurnOutlivesHarness(t *testing.T) {
	for _, mode := range []string{"exit", "forced-stop"} {
		t.Run(mode, func(t *testing.T) { testACPConfirmedTurnOutlivesHarness(t, mode) })
	}
}

func testACPConfirmedTurnOutlivesHarness(t *testing.T, mode string) {
	w, _, cwd := observationWorker(t)
	srv, store := w.srv.Load(), w.store
	identity, err := server.PrepareAppIdentityForRef("local", w.id, "local:"+w.id, store.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	hooks := srv.TranscriptHistoryHooks(w.id)
	store.SetHistoryHooks(hooks.Recorded, hooks.Published)
	srv.ReplaceAppIdentity(identity.WithRecordedLength(store.RecordedLength()), nil)
	srv.SetRetrySafeTurnFunctions(server.RetrySafeTurnFunctions{Start: w.start, Interrupt: w.interrupt})
	if !readServerThread(t, srv).Thread.Evener.Capabilities.Send {
		t.Fatal("live harness cannot send")
	}
	input := []appwire.InputItem{{Type: "text", Text: "final"}}
	payload, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := store.Begin("key", "final", payload)
	if err != nil {
		t.Fatal(err)
	}
	run := &acpRun{id: r.TurnID, updates: newACPUpdates(r.TurnID, w.emit, store.Append), done: make(chan struct{})}
	w.active = run
	srv.SetProcessingTurn(run.id)
	w.emit(events.New(events.ExecutionStartedData{TurnID: run.id}))
	results, err := w.child.StartPrompt(w.ctx, "final")
	if err != nil {
		t.Fatal(err)
	}
	result := <-results
	if result.Err != nil || result.Reason != acp.StopReasonEndTurn {
		t.Fatalf("final response: %+v", result)
	}
	// Hold the confirmed result until the observer has handled process exit.
	w.observeExit(w.child)
	if mode == "forced-stop" {
		stop := make(chan struct{})
		run.stop = stop
		if _, err := w.interrupt(w.ctx, appwire.TurnInterruptParams{ClientMutationID: "stop"}); err != nil {
			t.Fatal(err)
		}
		late := make(chan acpclient.PromptResult, 1)
		go func() {
			<-w.child.Done()
			late <- result
		}()
		result = w.awaitPrompt(late, stop, time.Millisecond)
	} else if err := os.WriteFile(filepath.Join(cwd, "exit"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	w.wg.Wait()
	w.mu.Lock()
	w.settleLocked(run, result)
	w.mu.Unlock()
	read := readServerThread(t, srv)
	if !threadCarriesText(read, "echo:final") || len(read.Thread.Turns) != 1 || read.Thread.Turns[0].ID != run.id || read.Thread.Turns[0].Status != appwire.TurnStatusCompleted {
		t.Fatalf("saved turn: %+v", read.Thread.Turns)
	}
	receipts, err := acpbridge.ReadMutationStatus(w.stateDir, schema.SessionMeta{ID: w.id, ACPHarness: "fixture"}, []string{"key"})
	if err != nil || len(receipts) != 1 || receipts[0].TurnID != run.id || receipts[0].ClientMutationID != "key" || receipts[0].ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("saved receipt: %+v, %v", receipts, err)
	}
	caps := read.Thread.Evener.Capabilities
	if caps.Send || caps.Interrupt || !caps.WindowRead || read.Thread.Status.Type != appwire.ThreadStatusSystemError || read.Thread.Evener.Failure == nil {
		t.Fatalf("exited harness: status=%s controls=%+v failure=%+v", read.Thread.Status.Type, caps, read.Thread.Evener.Failure)
	}
	// Only a harness that exits on its own is diagnosed: a forced Stop ends it.
	_, saved, err := acpbridge.LoadHarnessFailure(w.stateDir, w.id)
	if published := read.Thread.Evener.HarnessFailure != nil; err != nil || saved != (mode == "exit") || published != (mode == "exit") {
		t.Fatalf("harness failure saved=%t published=%t err=%v", saved, published, err)
	}
	if mode == "forced-stop" {
		replay, err := w.start(appwire.TurnStartParams{ClientMutationID: "key", Input: input})
		if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Turn.ID != run.id || replay.Turn.Status != appwire.TurnStatusCompleted {
			t.Fatalf("replayed start: %+v, %v", replay, err)
		}
		interrupted, err := w.interrupt(w.ctx, appwire.TurnInterruptParams{ClientMutationID: "stop"})
		if err != nil || interrupted.Receipt.Disposition != appwire.MutationDispositionReplayed || interrupted.Receipt.TurnID != run.id {
			t.Fatalf("replayed Stop: %+v, %v", interrupted, err)
		}
		_, err = w.start(appwire.TurnStartParams{ClientMutationID: "fresh", Input: input})
		if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeUnavailable {
			t.Fatalf("fresh send after retirement: %v", err)
		}
	}
}
