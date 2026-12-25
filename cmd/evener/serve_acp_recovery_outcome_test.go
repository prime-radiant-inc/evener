//go:build unix

package main

import (
	"context"
	"os"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// A recovery outcome persisted before a crash mid-write replays on the next
// open; an already-written user row is not duplicated, and the outcome is
// acknowledged only after the completion row lands.
func TestACPWorkerRecoveryReplaysOutcomeWithoutDuplicatingRecordedUserRow(t *testing.T) {
	stateDir, sessionID, cwd := t.TempDir(), "s-recovery-outcome", t.TempDir()
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer func() { _ = store.Close() }()
	input, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: store.UpdateMeta})
	if err != nil {
		t.Fatalf("open input journal: %v", err)
	}
	if _, err := input.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID: "recover-start", Input: []appwire.InputItem{{Type: "text", Text: "recovered text"}},
	}, schema.SessionActor{Kind: "human"}, false); err != nil {
		t.Fatalf("accept start: %v", err)
	}
	claim, ok, err := input.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim: %+v ok=%t err=%v", claim, ok, err)
	}
	// A Stop names the turn before its row is written, and its owner dies
	// before the Stop is through.
	died := make(chan struct{})
	go func() {
		defer close(died)
		_, err := input.InterruptTurn(appwire.TurnInterruptParams{ClientMutationID: "recover-stop"},
			agent.HeadlessInterruptSample{Running: true, CancelAndWait: runtime.Goexit})
		t.Errorf("the owner outlived its Stop: %v", err)
	}()
	<-died
	input, err = agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: store.UpdateMeta})
	if err != nil {
		t.Fatalf("reopen input journal after the Stop: %v", err)
	}
	first, err := input.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{}, Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil || len(first.Outcomes) != 1 {
		t.Fatalf("persist recovery outcome: %+v err=%v", first, err)
	}
	// Simulate a crash after the user row write and before the completion row
	// and acknowledgement.
	if err := store.BeginPromptTurn(claim.TurnID); err != nil {
		t.Fatalf("begin prompt turn: %v", err)
	}
	row := agent.HeadlessUserInputTurn("recover-start", claim.TurnID, "recovered text", acpHumanActor())
	if err := store.RecordPromptTurn(row); err != nil {
		t.Fatalf("record user row: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("close archive before recovery: %v", err)
	}
	reopened, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("reopen archive: %v", err)
	}
	var recoveryRecords []transcript.Record
	reopened.SetHistoryHooks(func(r transcript.Record) {
		recoveryRecords = append(recoveryRecords, r)
	}, func(int64, *appwire.ConversationProvenanceState) {})
	reopenedInput, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: reopened.UpdateMeta})
	if err != nil {
		t.Fatalf("reopen input journal: %v", err)
	}
	w := &acpWorker{ctx: context.Background(), id: sessionID, stateDir: stateDir, store: reopened, input: reopenedInput, profile: "fixture"}
	if err := w.recoverInputs(); err != nil {
		t.Fatalf("recoverInputs: %v", err)
	}
	userRows, completions := 0, 0
	for _, record := range recoveryRecords {
		switch record.Turn.Kind {
		case schema.TurnUserInput:
			userRows++
		case schema.TurnCompletion:
			completions++
		}
	}
	if userRows != 0 || completions != 1 {
		t.Fatalf("recovery records = %d user, %d completion; want 0 user and 1 completion", userRows, completions)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close reopened archive: %v", err)
	}
	freshStore, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("open fresh archive: %v", err)
	}
	defer func() { _ = freshStore.Close() }()
	fresh := freshStore.TranscriptMutationIndex()
	if _, completed := fresh.Completions[claim.TurnID]; !completed {
		t.Fatal("recovery did not close the interrupted turn")
	}
	if mark, ok := fresh.Turns["recover-start"]; !ok || !mark.User {
		t.Fatalf("recovered user turn mark = %+v ok=%t", mark, ok)
	}
	second, err := reopenedInput.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{}, Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil {
		t.Fatalf("second recovery: %v", err)
	}
	if len(second.Outcomes) != 0 {
		t.Fatalf("acknowledged recovery outcome replayed: %+v", second.Outcomes)
	}
}

// A message that waited behind the turn its owner died in is no part of that
// turn. The stopped thread holds it under its turn, which runs once the thread is
// resumed, and the lost turn does not run again.
func TestACPResumeRunsTheMessageThatWaitedBehindTheLostTurn(t *testing.T) {
	r := newACPStartRun(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHarnessConfig(t, r.root, exe, []string{"-test.run=^TestServeACPWirePeer$", "--", "acp-wire-resumable-peer"})
	first, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	client := connectOwner(t, first)
	start := func(id, text string) string {
		response, err := client.TurnStart(t.Context(), appwire.TurnStartParams{
			Ref: first.WorkspaceRef, ExpectedInstanceID: first.SessionID, ClientMutationID: id,
			Input: []appwire.InputItem{{Type: "text", Text: text}},
		})
		if err != nil {
			t.Fatalf("turn/start %s: %v", id, err)
		}
		return response.Turn.ID
	}
	start("lost", "hold")
	testwait.Until(t, "the harness to receive the first message", func() bool { return len(readPromptTextsAt(t, r.wd)) == 1 })
	waiting := start("waiting", "next")
	stopWorker(t, done, stop)

	// The stopped thread is said to hold what the resume below runs.
	queue, held, err := agent.ReadPersistedClientMutationProjection(t.Context(), r.state, first.SessionID)
	if err != nil {
		t.Fatalf("read what the stopped thread holds: %v", err)
	}
	if queue.Depth != 0 || len(held) != 1 || held[0].ClientMutationID != "waiting" || held[0].TurnID != waiting {
		t.Errorf("the stopped thread holds %+v and %d queued messages, want the waiting message alone, for turn %q", held, queue.Depth, waiting)
	}

	resumed, done, stop := r.startRegistered(t, "--resume", first.SessionID, "--acp-harness", "fixture")
	client = connectOwner(t, resumed)
	var ran appwire.Turn
	testwait.Until(t, "the waiting message's turn to end", func() bool {
		turns := readOwnerThread(t, client, resumed).Turns
		at := slices.IndexFunc(turns, func(turn appwire.Turn) bool { return turn.ID == waiting })
		if at < 0 {
			return false
		}
		ran = turns[at]
		return ran.Status != appwire.TurnStatusInProgress
	})
	if ran.Status != appwire.TurnStatusCompleted {
		t.Errorf("the waiting message's turn is %q, want %q", ran.Status, appwire.TurnStatusCompleted)
	}
	if prompts := readPromptTextsAt(t, r.wd); !slices.Equal(prompts, []string{"hold", "next"}) {
		t.Errorf("the harness received %q, want each message once, in order", prompts)
	}
	stopWorker(t, done, stop)
}

// An owner writes a message down before it gives it to the harness. One that a
// killed owner had only taken runs once when the thread is resumed. One that the
// harness may have had is closed and is not sent again.
func TestACPResumeOfTheTurnItsOwnerWasKilledIn(t *testing.T) {
	for name, tc := range map[string]struct {
		// open begins a turn, kills the owner in it and returns the turn's id.
		open    func(t *testing.T, f *acpMCPFixture, client *appwire.Client, entry rendezvous.Entry, kill func()) string
		status  string
		prompts []string
	}{
		"before the message was written down": {
			open: func(t *testing.T, f *acpMCPFixture, _ *appwire.Client, entry rendezvous.Entry, kill func()) string {
				kill()
				input, err := agent.NewHeadlessClientMutationStore(f.state, entry.SessionID, agent.HeadlessClientMutationConfig{})
				if err != nil {
					t.Fatalf("open input journal: %v", err)
				}
				if _, err := input.AcceptTurnStart(appwire.TurnStartParams{
					ClientMutationID: "taken", Input: []appwire.InputItem{{Type: "text", Text: "taken"}},
				}, acpHumanActor(), false); err != nil {
					t.Fatalf("accept start: %v", err)
				}
				claim, ok, err := input.ClaimNextTurn(false)
				if err != nil || !ok {
					t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
				}
				return claim.TurnID
			},
			status:  appwire.TurnStatusCompleted,
			prompts: []string{"taken", "after"},
		},
		"while the harness had the message": {
			open: func(_ *testing.T, f *acpMCPFixture, client *appwire.Client, entry rendezvous.Entry, kill func()) string {
				held := f.startHeldTurn(client, entry)
				kill()
				return held.Turn.ID
			},
			status:  appwire.TurnStatusInterrupted,
			prompts: []string{"hold", "after"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			f.writeHarnesses(f.wireHarness("acp-wire-resumable-peer"))
			owner := startDelegationServe(t, f)
			client, entry := dialDelegationServe(f.ctx, t, owner)
			turnID := tc.open(t, f, client, entry, func() {
				if err := syscall.Kill(-owner.cmd.Process.Pid, syscall.SIGKILL); err != nil {
					t.Fatalf("kill the owner: %v", err)
				}
				_ = owner.wait(t, 15*time.Second)
				client.Close()
			})

			resumed := startDelegationServe(t, f, "--resume", entry.SessionID)
			client, entry = dialDelegationServe(f.ctx, t, resumed)
			defer client.Close()
			f.waitTurnSettled(client, entry, appwire.Turn{ID: turnID})
			after, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
				Ref: entry.WorkspaceRef, ExpectedInstanceID: entry.SessionID, ClientMutationID: "after",
				Input: []appwire.InputItem{{Type: "text", Text: "after"}},
			})
			if err != nil {
				t.Fatalf("turn/start after the resume: %v", err)
			}
			f.waitTurnSettled(client, entry, after.Turn)

			turns := readOwnerThread(t, client, entry).Turns
			at := slices.IndexFunc(turns, func(turn appwire.Turn) bool { return turn.ID == turnID })
			if turns[at].Status != tc.status {
				t.Errorf("the turn is %q after the resume, want %q", turns[at].Status, tc.status)
			}
			if prompts := readPromptTextsAt(t, f.wd); !slices.Equal(prompts, tc.prompts) {
				t.Errorf("the harness received %q, want %q", prompts, tc.prompts)
			}
		})
	}
}
