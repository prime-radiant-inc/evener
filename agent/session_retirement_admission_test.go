package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/retirement"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestRetirementAcceptedStartBlocksBeforeRunnerWake(t *testing.T) {
	t.Parallel()
	testRetirementPendingStart(t, false)
}

func TestRetirementClaimedStartBlocksBeforeTurn(t *testing.T) {
	t.Parallel()
	testRetirementPendingStart(t, true)
}

// Removing pending/claimed durable input from the predicate would allow a
// process retirement to strand input before its runner has executed anything.
func testRetirementPendingStart(t *testing.T, claimFirst bool) {
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	p := appwire.TurnStartParams{ClientMutationID: "retirement-start-race", Input: []appwire.InputItem{{Type: "text", Text: "opaque-input"}}}
	response, err := root.AcceptClientMutationStart(p)
	if err != nil {
		t.Fatal(err)
	}
	if claimFirst {
		claimed, ok, err := root.claimClientMutationStart()
		if err != nil || !ok || claimed.StableTurnID != response.Turn.ID {
			t.Fatalf("claim: %#v %v %v", claimed, ok, err)
		}
	}
	claim, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil {
		t.Fatal("retired accepted or claimed input before runner wake")
	}
	if !slices.ContainsFunc(snapshot.Blockers, func(b RetirementBlocker) bool { return b.Category == "input" && b.SessionID == root.ID() }) {
		t.Fatalf("missing input blocker: %+v", snapshot)
	}
	replay, err := root.AcceptClientMutationStart(p)
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || response.Turn.ID == "" || replay.Turn.ID != response.Turn.ID || response.Receipt.TurnID != response.Turn.ID || replay.Receipt.TurnID != response.Turn.ID || response.Receipt.ProjectionState != appwire.MutationProjectionPending || replay.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("wrong acceptance/replay identity or receipt: %#v %#v", response, replay)
	}
	journal := root.clientMutations.Snapshot()
	pending := journal.PendingExecutions[p.ClientMutationID]
	wantAccepted := uint64(0)
	if claimFirst {
		wantAccepted = 1
	}
	if pending.TurnID != response.Turn.ID || !reflect.DeepEqual(pending.Input, p.Input) || len(journal.PendingExecutions) != 1 || journal.AcceptedTurns != wantAccepted {
		t.Fatalf("replay duplicated or changed input: %#v", journal)
	}
}

func retirementRefusalRoot(t *testing.T) (*Session, *RetirementController) {
	t.Helper()
	root := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(root.Close)
	// Persist real rejected history so refusal must preserve an existing primary
	// journal, not merely leave an absent file absent.
	_, err := root.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "seed-rejected", Index: 0})
	if err == nil {
		t.Fatal("expected empty queue rejection")
	}
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, snapshot, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %+v", err, snapshot)
	}
	return root, c
}

func TestRetirementClaimFirstPreservesOriginalJournal(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{{Type: "text", Text: "opaque-input"}}
	cases := []struct {
		name   string
		effect func(*Session) error
	}{
		{"start", func(s *Session) error {
			_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "refused-start", Input: input})
			return err
		}},
		{"queue", func(s *Session) error {
			_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "refused-queue", Input: input})
			return err
		}},
		{"steer", func(s *Session) error {
			_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "refused-steer", Input: input})
			return err
		}},
		{"drain", func(s *Session) error {
			_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "refused-drain", Input: input})
			return err
		}},
		{"promote", func(s *Session) error {
			_, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "refused-promote"})
			return err
		}},
		{"cancel", func(s *Session) error {
			_, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "refused-cancel"})
			return err
		}},
		{"interrupt", func(s *Session) error {
			_, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "refused-interrupt"}, func() { t.Error("refused interrupt invoked callback") })
			return err
		}},
		{"pre-turn-claim", func(s *Session) error {
			_, ok, err := s.claimClientMutationStart()
			if ok {
				t.Error("refused claim returned work")
			}
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := retirementRefusalRoot(t)
			before := root.clientMutations.Snapshot()
			path := mutationstore.FilePath(root.stateDir, root.ID())
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.effect(root); !errors.Is(err, ErrRetirementUnavailable) {
				t.Errorf("effect error = %v, want retirement unavailable", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(original, after) {
				t.Error("refused effect changed original journal bytes")
			}
			if !reflect.DeepEqual(before, root.clientMutations.Snapshot()) {
				t.Error("refused effect changed journal snapshot")
			}
		})
	}
}

func TestRetirementEffectRefusalReportsError(t *testing.T) {
	t.Parallel()
	root, _ := retirementRefusalRoot(t)
	effects, ok := any(root).(interface {
		SetReasoningEffort(string) error
		Steer(string) error
	})
	if !ok {
		t.Fatal("reasoning and steering effects do not report lifecycle errors")
	}
	beforeEffort := root.cfg.ReasoningEffort
	beforeQueue := root.SteeringQueueSnapshot()
	if err := effects.SetReasoningEffort("high"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Errorf("reasoning error: %v", err)
	}
	if err := effects.Steer("opaque-input"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Errorf("steer error: %v", err)
	}
	if root.cfg.ReasoningEffort != beforeEffort || !reflect.DeepEqual(beforeQueue, root.SteeringQueueSnapshot()) {
		t.Fatal("refused effect changed session")
	}
}

func TestRetirementAdmissionDirectEffects(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		effect func(*Session) error
	}{
		{"model", func(s *Session) error { return s.SetModel("", "gpt-5.2") }},
		{"vision", func(s *Session) error { return s.SetVisionModel("off") }},
		{"compact", func(s *Session) error { return s.Compact(context.Background()) }},
		{"goal", func(s *Session) error { _, err := s.SetGoal(context.Background(), "opaque-goal"); return err }},
		{"enqueue", func(s *Session) error { return s.Enqueue(context.Background(), "opaque-input") }},
		{"enqueue-images", func(s *Session) error { return s.EnqueueWithImages(context.Background(), "opaque-input", nil) }},
		{"drain", func(s *Session) error { return s.DrainAsSteer(context.Background()) }},
		{"drain-input", func(s *Session) error { return s.DrainAsSteerWithInput(context.Background(), "opaque-input", nil) }},
		{"promote", func(s *Session) error { return s.PromoteQueuedAsSteer(context.Background(), 0, "") }},
		{"cancel", func(s *Session) error { _, _, err := s.CancelQueued(context.Background(), 0, ""); return err }},
		{"turn", func(s *Session) error {
			_, err := s.ProcessInput(context.Background(), "opaque-input", nil)
			return err
		}},
		{"steer-kind", func(s *Session) error { return s.steerKind("opaque-input", "") }},
		{"steer-task", func(s *Session) error { return s.steerTaskCompletion("opaque-input", nil) }},
		{"steer-provenance", func(s *Session) error { return s.steerWithProvenance("opaque-input", nil, "") }},
		{"steer-images", func(s *Session) error { return s.SteerWithImages("opaque-input", nil) }},
		{"steer-user", func(s *Session) error { return s.SteerFromUser("opaque-input") }},
		{"steer-user-images", func(s *Session) error { return s.SteerFromUserWithImages("opaque-input", nil) }},
		{"hook", func(s *Session) error { return s.deliverHookContext("opaque-input") }},
		{"fold", func(s *Session) error { return s.steerKindForFold("opaque-input", "", naming.UngatedFoldRevision) }},
		{"task-tool-dependency", func(s *Session) error { return newToolDeps(s).sendTaskCompletionSteering("opaque-input", nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := retirementRefusalRoot(t)
			before := root.clientMutations.Snapshot()
			if err := tc.effect(root); !errors.Is(err, ErrRetirementUnavailable) {
				t.Errorf("effect error = %v, want retirement unavailable", err)
			}
			if !reflect.DeepEqual(before, root.clientMutations.Snapshot()) {
				t.Error("direct effect changed durable journal")
			}
		})
	}
}

func TestRetirementAdmissionNotificationStaysPending(t *testing.T) {
	t.Parallel()
	root, _ := retirementRefusalRoot(t)
	if root.enqueueSystemNotification("opaque-notice") {
		t.Fatal("refused notification was acknowledged")
	}
	if len(root.SteeringQueueSnapshot()) != 0 {
		t.Fatal("refused notification enqueued")
	}
}

// The only substituted dependency is the OS filesystem. Every store serializer,
// validation, write, fsync, rename, projection and replay path remains real.
type retirementBarrierFS struct {
	afero.Fs
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}
type retirementBarrierFile struct {
	afero.File
	fs *retirementBarrierFS
}

func (f *retirementBarrierFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &retirementBarrierFile{File: file, fs: f}, nil
}
func (f *retirementBarrierFile) Write(data []byte) (int, error) {
	f.fs.once.Do(func() { close(f.fs.entered); <-f.fs.resume })
	return f.File.Write(data)
}

func TestRetirementAdmissionFilesystemBarrier(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"start", "queue", "steer", "drain", "promote", "cancel", "interrupt", "pre-turn-claim"} {
		t.Run(name, func(t *testing.T) {
			root := newQueuePersistTestSession(t, t.TempDir())
			defer root.Close()
			input := []appwire.InputItem{{Type: "text", Text: "opaque-input"}}
			if name == "pre-turn-claim" || name == "interrupt" {
				if _, err := root.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "seed-start", Input: input}); err != nil {
					t.Fatal(err)
				}
			}
			if name == "promote" || name == "cancel" {
				if _, err := root.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "seed-queue", Input: input}); err != nil {
					t.Fatal(err)
				}
			}
			if err := root.ensureClientMutationStore(); err != nil {
				t.Fatal(err)
			}
			c, err := NewRetirementController(0, clock.Real())
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachRoot(root); err != nil {
				t.Fatal(err)
			}
			var releaseOnce sync.Once
			fs := &retirementBarrierFS{Fs: afero.NewOsFs(), entered: make(chan struct{}), resume: make(chan struct{})}
			resume := func() { releaseOnce.Do(func() { close(fs.resume) }) }
			defer resume()
			barrierStore, err := mutationstore.New(fs, root.stateDir, root.id, mutationstore.Faults{})
			if err != nil {
				t.Fatal(err)
			}
			root.clientMutations = barrierStore
			effect := func() (any, error) {
				switch name {
				case "start":
					return root.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "barrier-start", Input: input})
				case "queue":
					return root.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "barrier-queue", Input: input})
				case "steer":
					return root.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "barrier-steer", Input: input})
				case "drain":
					return root.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "barrier-drain", Input: input})
				case "promote":
					return root.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "barrier-promote"})
				case "cancel":
					return root.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "barrier-cancel"})
				case "interrupt":
					return root.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "barrier-interrupt"}, nil)
				case "pre-turn-claim":
					item, ok, err := root.claimClientMutationStart()
					if !ok && err == nil {
						return item, errors.New("no start claimed")
					}
					return item, err
				default:
					panic("unknown test case")
				}
			}
			type result struct {
				value any
				err   error
			}
			done := make(chan result, 1)
			go func() { v, err := effect(); done <- result{v, err} }()
			select {
			case <-fs.entered:
			case r := <-done:
				t.Fatalf("effect missed write barrier: %v", r.err)
			case <-time.After(5 * time.Second):
				t.Fatal("write barrier was not reached")
			}
			// The claim must return before the filesystem is released, not wait for I/O.
			claimDone := make(chan error, 1)
			go func() {
				claim, snapshot, err := c.TryClaim(true)
				if err == nil && (claim != nil || !slices.ContainsFunc(snapshot.Blockers, func(b RetirementBlocker) bool { return b.Category == "input" && b.SessionID == root.ID() })) {
					err = errors.New("write did not hold input admission")
				}
				claimDone <- err
			}()
			select {
			case err := <-claimDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("claim waited on mutation journal I/O")
			}
			resume()
			first := <-done
			if first.err != nil {
				t.Fatal(first.err)
			}
			store := root.clientMutations
			// Cold-load the primary file through the production loader, not a snapshot
			// copied from the writer. Restore normalization is deliberately retained.
			cold, err := newClientMutationStore(root.stateDir, root.ID())
			if err != nil {
				t.Fatal(err)
			}
			before := store.Snapshot()
			if name == "pre-turn-claim" {
				pending := before.PendingExecutions["seed-start"]
				if pending.ExecutionState != "claimed" || pending.TurnID == "" || !reflect.DeepEqual(pending.Input, input) {
					t.Fatalf("claim lost durable payload: %#v", pending)
				}
				if cold.Snapshot().PendingExecutions["seed-start"].TurnID != pending.TurnID {
					t.Fatal("cold load changed claimed identity")
				}
				root.clientMutations = cold
				replay, err := root.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "seed-start", Input: input})
				if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Receipt.ProjectionState != appwire.MutationProjectionPending || replay.Turn.ID != pending.TurnID || replay.Receipt.TurnID != pending.TurnID {
					t.Fatalf("cold pre-turn retry: %#v %v", replay, err)
				}
				if len(cold.Snapshot().Journal) != len(before.Journal) {
					t.Fatal("cold pre-turn retry duplicated intent")
				}
				return
			}
			root.clientMutations = cold
			replay, replayErr := effect()
			if replayErr != nil {
				t.Fatal(replayErr)
			}
			var accepted, replayed struct{ Receipt appwire.MutationReceipt }
			b, err := json.Marshal(first.value)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(b, &accepted); err != nil {
				t.Fatal(err)
			}
			b, err = json.Marshal(replay)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(b, &replayed); err != nil {
				t.Fatal(err)
			}
			if accepted.Receipt.Disposition != appwire.MutationDispositionApplied || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || accepted.Receipt.TurnID != replayed.Receipt.TurnID || !reflect.DeepEqual(accepted.Receipt.QueueEntryIDs, replayed.Receipt.QueueEntryIDs) {
				t.Fatalf("cold retry changed identity: %#v %#v", accepted, replayed)
			}
			if len(before.Journal) != len(cold.Snapshot().Journal) {
				t.Fatal("retry duplicated journal intent")
			}
		})
	}
}

func TestRetirementStartReplayExecutesOnce(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	defer unblock()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		close(entered)
		<-resume
		return agenttest.FinalResponse("opaque-result")
	})
	root.client.Register(adapter)
	root.profile = withTestSessionNamer(root.client, root.profile)
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err = c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	params := appwire.TurnStartParams{ClientMutationID: "replay-executes-once", Input: []appwire.InputItem{{Type: "text", Text: "opaque-input"}}}
	accepted, err := root.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := root.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Receipt.Disposition != appwire.MutationDispositionApplied || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || accepted.Receipt.ProjectionState != appwire.MutationProjectionPending || replay.Receipt.ProjectionState != appwire.MutationProjectionPending || accepted.Turn.ID == "" || replay.Turn.ID != accepted.Turn.ID {
		t.Fatalf("pending acceptance/replay: %#v %#v", accepted, replay)
	}
	done := make(chan error, 1)
	go func() {
		_, ok, err := root.ProcessClientMutationStart(context.Background(), nil)
		if !ok && err == nil {
			err = errors.New("runner did not claim input")
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("runner missed provider: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("provider not entered")
	}
	if claim, _, err := c.TryClaim(true); err != nil || claim != nil {
		t.Fatalf("active turn claimed: %v", err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	reflected, err := root.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatal(err)
	}
	if reflected.Receipt.Disposition != appwire.MutationDispositionReplayed || reflected.Receipt.ProjectionState != appwire.MutationProjectionReflected || reflected.Turn.ID != accepted.Turn.ID || reflected.Receipt.TurnID != accepted.Turn.ID {
		t.Fatalf("settled replay: %#v", reflected)
	}
	if _, ok, err := root.ProcessClientMutationStart(context.Background(), nil); err != nil || ok {
		t.Fatalf("replay reran: %v %v", ok, err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider executions = %d, want one", got)
	}
	var users []schema.Turn
	root.mu.Lock()
	for _, turn := range root.history {
		if turn.Kind == schema.TurnUserInput {
			users = append(users, turn)
		}
	}
	root.mu.Unlock()
	if len(users) != 1 || users[0].ClientMutationID != params.ClientMutationID || users[0].StableTurnID != accepted.Turn.ID || users[0].Message.Text() != params.Input[0].Text {
		t.Fatalf("user input identity: %#v", users)
	}
	// Check the original primary transcript independently, not a reconstruction
	// from the in-memory history or the acceptance response.
	primary, err := os.ReadFile(root.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(primary), []byte("\n"))
	header, err := transcript.DecodeHeader(lines[0])
	if err != nil || header.SessionID != root.ID() {
		t.Fatalf("primary header: %#v %v", header, err)
	}
	var primaryUsers []schema.Turn
	for _, line := range lines[1:] {
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			t.Fatal(err)
		}
		if entry.Turn.Kind == schema.TurnUserInput {
			primaryUsers = append(primaryUsers, entry.Turn)
		}
	}
	if len(primaryUsers) != 1 || primaryUsers[0].ClientMutationID != params.ClientMutationID || primaryUsers[0].StableTurnID != accepted.Turn.ID || primaryUsers[0].Message.Text() != params.Input[0].Text {
		t.Fatalf("primary transcript user input identity: %#v", primaryUsers)
	}
	settled := root.clientMutations.Snapshot()
	if len(settled.PendingExecutions) != 0 || settled.AcceptedTurns != 1 || len(settled.Journal) != 1 {
		t.Fatalf("settlement did not retain one executed intent: %#v", settled)
	}
	if claim, snapshot, err := retirementClaimAfterFirstTurn(root, c); err != nil || claim == nil {
		t.Fatalf("terminal history blocked retirement: %v %+v", err, snapshot)
	}
}

func TestRetirementClaimFirstPrivateInputHandoffs(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"queue-claim", "steering-carrier-claim", "turn-owned-steer"} {
		t.Run(name, func(t *testing.T) {
			root, _ := retirementRefusalRoot(t)
			before := root.clientMutations.Snapshot()
			path := mutationstore.FilePath(root.stateDir, root.ID())
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			drainRetirementTestEvents(root)
			switch name {
			case "queue-claim":
				if got := root.popQueueHead(); got.ClientMutationID != "" {
					t.Fatal("refused queue claim returned input")
				}
			case "steering-carrier-claim":
				if _, ok := root.claimSteeringCarrierTurn(); ok {
					t.Fatal("refused carrier claimed")
				}
			case "turn-owned-steer":
				if root.trySteerTurnOwnedMessage(steeringMessage{Text: "opaque-input"}, admission.NewTurnOwner()) {
					t.Fatal("refused turn-owned steering appended")
				}
			}
			if name == "queue-claim" || name == "steering-carrier-claim" {
				if !slices.Contains(drainRetirementTestEvents(root), events.EventWarning) {
					t.Error("refused private claim did not report admission failure")
				}
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(original, after) || !reflect.DeepEqual(before, root.clientMutations.Snapshot()) || len(root.SteeringQueueSnapshot()) != 0 {
				t.Fatal("refused private handoff changed input")
			}
		})
	}
}

func drainRetirementTestEvents(root *Session) []events.EventKind {
	var kinds []events.EventKind
	for {
		select {
		case ev := <-root.Events():
			kinds = append(kinds, ev.Kind)
		default:
			return kinds
		}
	}
}

func TestRetirementAdmissionEnqueue(t *testing.T) {
	t.Parallel()
	root, _ := retirementRefusalRoot(t)
	if err := root.Enqueue(t.Context(), "opaque-queued"); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("Enqueue error: %v", err)
	}
	if got := root.queueDepth(); got != 0 {
		t.Fatalf("refused enqueue changed queue depth to %d", got)
	}
}

func TestRetirementAcceptedQueuedInputBlocks(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	if err := root.Enqueue(t.Context(), "opaque-queued"); err != nil {
		t.Fatal(err)
	}
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err = c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, snapshot, err := c.TryClaim(true)
	if err != nil || claim != nil || !slices.ContainsFunc(snapshot.Blockers, func(b RetirementBlocker) bool { return b.Category == "input" && b.SessionID == root.ID() }) {
		t.Fatalf("accepted queued input lost blocker: %v %+v", err, snapshot)
	}
}

func TestRetirementReasoningPersistenceError(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	root.cfg.testOnly.metaFS = afero.NewReadOnlyFs(afero.NewOsFs())
	if err := root.SetReasoningEffort("high"); err == nil {
		t.Fatal("reasoning setter hid metadata persistence failure")
	}
	if root.ReasoningEffort() != "high" {
		t.Fatal("setter must report save failure after mutation")
	}
}

// The serve loop probes for a runnable durable start after every message it
// processes, including right after the turn that just settled. A probe that
// finds nothing to run is not admitted work: it must leave the settled instant,
// and so the idle deadline, where the settlement put it. Counting it as work
// restarted the interval at whenever the probe happened to run, which under
// load was after virtual time had already moved on.
func TestRetirementIdleStartProbeKeepsInterval(t *testing.T) {
	t.Parallel()
	root, c, settled := newSettledRetirementRoot(t)
	if _, processed, err := root.ProcessClientMutationStart(context.Background(), nil); err != nil || processed {
		t.Fatalf("idle probe = processed %v, err %v; want nothing to run", processed, err)
	}
	if got := c.Snapshot().EligibleSince; !got.Equal(settled) {
		t.Fatalf("idle probe moved the settled instant from %v to %v; it is not admitted work", settled, got)
	}
}

// A queued-input wake that finds no queued message and no user steering is the
// same kind of no-op as an idle start probe: it must not restart the idle
// interval either. Wakes are unconditional and coalesce, so one can arrive
// after the work it was sent for has already run.
func TestRetirementIdleQueuedInputWakeKeepsInterval(t *testing.T) {
	t.Parallel()
	root, c, settled := newSettledRetirementRoot(t)
	if _, processed, err := root.ProcessPendingUserInput(context.Background(), nil); err != nil || processed {
		t.Fatalf("idle wake = processed %v, err %v; want nothing to run", processed, err)
	}
	if got := c.Snapshot().EligibleSince; !got.Equal(settled) {
		t.Fatalf("idle wake moved the settled instant from %v to %v; it is not admitted work", settled, got)
	}
}

// User steering that a wake cannot carry -- parked by a failed attempt, or held
// by a Stop -- makes the wake a no-op just as an empty queue does, so it must
// not restart the idle interval either. The steer is a real durable one that a
// wake would carry but for the block, so each case fails if its own gate goes.
func TestRetirementUncarriableSteeringWakeKeepsInterval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		block func(t *testing.T, root *Session)
	}{
		{"parked", func(_ *testing.T, root *Session) { root.parkSteering() }},
		{"held", func(t *testing.T, root *Session) {
			if err := root.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				snapshot.SteeringHeld = true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, c, _ := newSettledRetirementRoot(t)
			if _, err := root.AcceptClientMutationSteer(appwire.TurnSteerParams{
				ClientMutationID: "retirement-uncarriable-steer",
				Input:            []appwire.InputItem{{Type: "text", Text: "opaque-steer"}},
			}); err != nil {
				t.Fatal(err)
			}
			if !root.hasPendingUserInputToRun() {
				t.Fatal("an accepted idle steer is not work for a wake; the block below would prove nothing")
			}
			tc.block(t, root)
			// Accepting the steer was admitted work; settle again after it.
			settled := settleRetirement(c)
			if _, processed, err := root.ProcessPendingUserInput(context.Background(), nil); err != nil || processed {
				t.Fatalf("wake = processed %v, err %v; want the steer left for the user", processed, err)
			}
			if got := c.Snapshot().EligibleSince; !got.Equal(settled) {
				t.Fatalf("wake moved the settled instant from %v to %v; it ran nothing", settled, got)
			}
		})
	}
}

// newSettledRetirementRoot returns an idle root with its client mutation store
// open, attached to a controller whose settled instant is already recorded, so
// the call under test is the only thing that can move it.
func newSettledRetirementRoot(t *testing.T) (*Session, *RetirementController, time.Time) {
	t.Helper()
	root := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(root.Close)
	if err := root.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	clk := agenttest.NewFakeClock()
	c, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	return root, c, settleRetirement(c)
}

// settleRetirement records the controller's settled instant through Run's
// first evaluation, and returns it.
func settleRetirement(c *RetirementController) time.Time {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Run(ctx, func(context.Context, *RetirementClaim) error { return nil }, nil)
	}()
	deadline := time.Now().Add(10 * time.Second)
	var settled time.Time
	for time.Now().Before(deadline) {
		if settled = c.Snapshot().EligibleSince; !settled.IsZero() {
			break
		}
		runtime.Gosched()
	}
	cancel()
	<-done
	if settled.IsZero() {
		panic("settleRetirement: Run did not establish EligibleSince")
	}
	return settled
}

// residencyWakeRig is one session under a retirement controller, with both
// input wakes recorded. The wakes fire synchronously inside the controller
// call that reopens admission, so a test reads them with no wait at all:
// their presence or absence is the assertion, and a missing wake fails on the
// first read rather than after a timeout.
type residencyWakeRig struct {
	root *Session
	c    *RetirementController
	woke chan struct{}
}

func newResidencyWakeRig(t *testing.T, adapter *fakeAdapter) *residencyWakeRig {
	t.Helper()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(adapter)
	// The session namer runs on its own goroutine and, with no cheap model
	// configured, names with the session model -- which is the adapter this
	// test scripts. It would take the one scripted turn and leave the real
	// turn answering with bare text, intermittently and only under load. The
	// namer gets its own provider so the script is the turn's alone.
	root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(root.Close)
	if err := root.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	c, err := NewRetirementController(time.Hour, agenttest.NewFakeClock())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	settleRetirement(c)
	rig := &residencyWakeRig{root: root, c: c, woke: make(chan struct{}, 8)}
	root.SetPendingUserInputWakeFunc(rig.record)
	root.SetClientMutationStartWakeFunc(rig.record)
	return rig
}

func (r *residencyWakeRig) record() {
	select {
	case r.woke <- struct{}{}:
	default:
	}
}

// drain forgets the wakes acceptance already sent, so the next assertion sees
// only what the transition under test owes.
func (r *residencyWakeRig) drain() {
	for {
		select {
		case <-r.woke:
		default:
			return
		}
	}
}

// refuseClaim drives the refusal a non-resident phase produces over this
// session's own admitted work, and returns the snapshot it presented.
func (r *residencyWakeRig) refuseClaim(t *testing.T) RetirementSnapshot {
	t.Helper()
	claim, snap, err := r.c.TryManualClaim(context.Background())
	if claim != nil || err != nil {
		t.Fatalf("TryManualClaim = claim %v, err %v; want the refusal this work owes", claim, err)
	}
	if snap.Phase != "resident" {
		t.Fatalf("phase after the refusal = %q, want resident", snap.Phase)
	}
	return snap
}

// TestResidencyReturnWakesRunnableQueuedInput pins the queued-input half.
//
// beginRetirementMutation refuses every lease while the controller's phase is
// not resident, so the serve loop's queued-input probe can find runnable
// durable input and still have its claim refused. The refusal returns the
// controller to resident, and that return is what makes the input claimable
// again. Nothing observed it on the input path: Changed notifies only Run, and
// the client already holds its Applied receipt, so no later accept arrives to
// send a wake.
//
// The test supplies no wake of its own. It asserts the session's own wake
// fired for the transition, then relays that wake, which is the serve loop's
// response.
func TestResidencyReturnWakesRunnableQueuedInput(t *testing.T) {
	t.Parallel()
	rig := newResidencyWakeRig(t, newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "the queued message ran") }))
	if _, err := rig.root.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "residency-return-queue",
		Input:            clientMutationInput("run me when residency returns", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if !rig.root.hasPendingUserInputToRun() {
		t.Fatal("the probe reports nothing runnable, so the refusal below would prove nothing")
	}
	rig.drain()

	rig.refuseClaim(t)

	if !rig.root.hasPendingUserInputToRun() {
		t.Fatal("the refused claim consumed the work; the wake below would prove nothing")
	}
	select {
	case <-rig.woke:
	default:
		t.Fatal("no wake followed the return to resident: the queued input is durably accepted, runnable, and nothing will look again")
	}

	// The wake is what the serve loop answers.
	if _, ran, err := rig.root.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput after the wake = ran %v, err %v; want the queued message to run", ran, err)
	}
}

// TestResidencyReturnWakesRunnableClientMutationStart pins the start half.
// A pending start takes the same admission lease (ProcessClientMutationStart)
// and is the same retirement evidence (PendingExecutions), so the same refusal
// strands it -- and hasPendingUserInputToRun does not report a start, so the
// queued-input wake alone would leave it durably accepted and unrun.
func TestResidencyReturnWakesRunnableClientMutationStart(t *testing.T) {
	t.Parallel()
	rig := newResidencyWakeRig(t, newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "the accepted start ran") }))
	response, err := rig.root.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "residency-return-start",
		Input:            clientMutationInput("run me when residency returns", nil, nil),
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, runnable := rig.root.runnableClientMutationStartTurnID(); !runnable {
		t.Fatal("the start is not runnable, so the refusal below would prove nothing")
	}
	rig.drain()

	rig.refuseClaim(t)

	if _, runnable := rig.root.runnableClientMutationStartTurnID(); !runnable {
		t.Fatal("the refused claim consumed the start; the wake below would prove nothing")
	}
	select {
	case <-rig.woke:
	default:
		t.Fatal("no wake followed the return to resident: the start is durably accepted, runnable, and nothing will look again")
	}

	// The wake is what the serve loop answers.
	claimed := ""
	_, ran, err := rig.root.ProcessClientMutationStart(context.Background(), func(turnID string, phase ClientMutationStartPhase) {
		if phase == ClientMutationStartClaimed {
			claimed = turnID
		}
	})
	if err != nil || !ran || claimed != response.Turn.ID {
		t.Fatalf("ProcessClientMutationStart after the wake = claimed %q ran %v err %v; want %q to run", claimed, ran, err, response.Turn.ID)
	}
}

// TestResidencyReturnOnAnIdleSessionWakesNothing pins the gate through Abort,
// the other return to resident: a retire with no accepted work must not kick
// the input paths, or every idle interval would send a wake that finds
// nothing.
func TestResidencyReturnOnAnIdleSessionWakesNothing(t *testing.T) {
	t.Parallel()
	rig := newResidencyWakeRig(t, &fakeAdapter{name: "openai"})
	if rig.root.hasPendingUserInputToRun() {
		t.Fatal("the idle session reports runnable work")
	}
	if _, runnable := rig.root.runnableClientMutationStartTurnID(); runnable {
		t.Fatal("the idle session has a runnable start")
	}
	rig.drain()

	// A settled session is claimable outright -- there is no work for the
	// evidence to refuse over -- so the return under test is the Abort that
	// abandons it.
	claim, snap, err := rig.c.TryManualClaim(context.Background())
	if claim == nil || err != nil {
		t.Fatalf("TryManualClaim on a settled session = claim %v, err %v; want the claim", claim, err)
	}
	if snap.Phase != "preparing" {
		t.Fatalf("phase while claimed = %q, want preparing", snap.Phase)
	}
	if err := rig.c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatalf("Abort: %v", err)
	}

	select {
	case <-rig.woke:
		t.Fatal("an idle session's return to resident sent a wake, so the gate does not hold")
	default:
	}
}

// retirementPrepareFixture builds a root session with an attached controller and
// returns both, plus the claim a manual TryClaim produced.
func retirementPrepareFixture(t *testing.T) (*Session, *RetirementController, *RetirementClaim) {
	t.Helper()
	root := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(func() { root.Close() })
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("TryClaim: %v", err)
	}
	if claim == nil {
		t.Fatalf("fixture was not claimable: %+v", state)
	}
	return root, c, claim
}

// TestRetirementPreparationCorruptTranscriptStaysResident is the plan's Step 1
// primary-file failure case: the real transcript file is replaced with garbage,
// preparation must refuse it, the session stays resident, and admission reopens.
func TestRetirementPreparationCorruptTranscriptStaysResident(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	path := root.TranscriptPath()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not-json\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Error(err)
		}
	})
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatal(err)
	}
	// Either the evidence read or preparation must refuse the corrupt original.
	if claim != nil {
		if _, err := c.Prepare(context.Background(), claim); err == nil {
			t.Fatal("preparation accepted corrupt original transcript")
		}
		if err := c.Abort(claim, "prepare_failed"); err != nil {
			t.Fatal(err)
		}
	} else if !slices.ContainsFunc(state.Blockers, func(b RetirementBlocker) bool {
		return b.Category == "persistence"
	}) {
		t.Fatalf("corruption lacked persistence diagnostic: %+v", state)
	}
	if got := c.Snapshot().Phase; got != "resident" {
		t.Fatalf("phase = %s", got)
	}
	release, err := c.BeginMutation(root.ID(), "input")
	if err != nil {
		t.Fatalf("preparation failure closed admission: %v", err)
	}
	release()
}

// TestRetirementPreparationMetadataWriteFailureStaysResident forces the
// metadata write through SessionConfig.testOnly.metaFS to fail; preparation
// must surface the persistence error instead of succeeding.
func TestRetirementPreparationMetadataWriteFailureStaysResident(t *testing.T) {
	t.Parallel()
	root, c, claim := retirementPrepareFixture(t)
	root.cfg.testOnly.metaFS = afero.NewReadOnlyFs(afero.NewMemMapFs())
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a failed metadata write")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	if got := c.Snapshot().Phase; got != "resident" {
		t.Fatalf("phase = %s", got)
	}
}

// TestRetirementPreparationCorruptMutationStaysResident replaces the committed
// client-mutation snapshot with malformed JSON; readiness reads the primary
// file, so preparation must refuse it.
func TestRetirementPreparationCorruptMutationStaysResident(t *testing.T) {
	root, c, claim := retirementPrepareFixture(t)
	path := mutationstore.FilePath(root.stateDir, root.id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if original == nil {
			_ = os.Remove(path)
			return
		}
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Error(err)
		}
	})
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a corrupt client mutation snapshot")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

// TestRetirementPreparationMissingStateDirStaysResident proves a session with
// no durable state cannot be validated as reconstructible.
func TestRetirementPreparationMissingStateDirStaysResident(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	root, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer root.Close()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("TryClaim: claim=%v err=%v", claim, err)
	}
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a session without a state directory")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

// TestRetirementPreparationStaleClaimRefused proves Prepare requires the exact
// live preparation and never manufactures one from an aborted claim.
func TestRetirementPreparationStaleClaimRefused(t *testing.T) {
	t.Parallel()
	_, c, claim := retirementPrepareFixture(t)
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted an aborted claim")
	}
	if _, err := c.Prepare(context.Background(), nil); err == nil {
		t.Fatal("preparation accepted a nil claim")
	}
}

// TestRetirementPreparationCorruptTaskStoreStaysResident proves preparation
// finishes/flushes the session's durable task store and surfaces a corrupt
// primary task file as a persistence failure rather than a warning.
func TestRetirementPreparationCorruptTaskStoreStaysResident(t *testing.T) {
	root, c, claim := retirementPrepareFixture(t)
	path := filepath.Join(root.stateDir, "tasks", root.id+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a corrupt task store")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	if got := c.Snapshot().Phase; got != "resident" {
		t.Fatalf("phase = %s", got)
	}
}

// TestRetirementPreparationCapturesOccupiedLane proves preparation carries the
// occupied managed lane's identity and lock ownership, verified against the
// live lock, rather than only refusing a bad lane in tree evidence.
func TestRetirementPreparationCapturesOccupiedLane(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create lane: %v", err)
	}
	lanePath := res["path"].(string)
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(r.s); err != nil {
		t.Fatal(err)
	}
	claim, state, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("TryClaim: %v", err)
	}
	if claim == nil {
		t.Fatalf("lane fixture was not claimable: %+v", state)
	}
	prep, err := c.Prepare(context.Background(), claim)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(prep.lanes) != 1 {
		t.Fatalf("preparation lanes = %+v, want the occupied lane", prep.lanes)
	}
	lane := prep.lanes[0]
	if lane.sessionID != r.s.id || lane.path != lanePath || lane.branch == "" || lane.owner == "" {
		t.Fatalf("lane evidence = %+v (want session %q path %q with branch and owner)", lane, r.s.id, lanePath)
	}
}

// TestRetirementPreparationFailureEmitsNoTerminalEventOrClose proves plan 572's
// requirement that a preparation failure leaves the session resident: no
// session-end event is emitted and the job and delegate stores stay open.
func TestRetirementPreparationFailureEmitsNoTerminalEventOrClose(t *testing.T) {
	t.Parallel()
	root, c, claim := retirementPrepareFixture(t)
	evs, mu, _ := collectEvents(root)
	path := root.TranscriptPath()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(path, original, 0o600) })
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a corrupt transcript")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := root.jobManager.listing().ListPage(jobview.Filter{IncludeNested: true}); err != nil {
		t.Fatalf("preparation failure closed the job store: %v", err)
	}
	if _, err := root.delegateController.store.Load(); err != nil {
		t.Fatalf("preparation failure closed the delegate store: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, ev := range *evs {
		if ev.Kind == events.EventSessionEnd {
			t.Fatalf("preparation failure emitted a session-end event: %+v", ev)
		}
	}
	if root.state == SessionClosed {
		t.Fatal("preparation failure closed the session")
	}
}

// TestRetirementPreparationWrongOwnerLaneStaysResident exercises the lane
// verification error branches: a foreign-locked and an unlocked occupied lane
// both refuse preparation.
func TestRetirementPreparationWrongOwnerLaneStaysResident(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, r *scriptedLaneRepo, lanePath string)
		want   string
	}{
		{name: "foreign owner", mutate: func(t *testing.T, r *scriptedLaneRepo, lanePath string) {
			r.setLaneLock(t, lanePath, "foreign-owner-marker")
		}, want: "another owner"},
		{name: "unlocked", mutate: func(t *testing.T, r *scriptedLaneRepo, lanePath string) {
			r.unlockLane(t, lanePath)
		}, want: "not locked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sr := newScriptedLaneRepo(t)
			r := sr.wt()
			res, err := r.create(t, map[string]any{"name": "lane"})
			if err != nil {
				t.Fatalf("create lane: %v", err)
			}
			lanePath := res["path"].(string)
			tc.mutate(t, sr, lanePath)
			c, err := NewRetirementController(0, clock.Real())
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachRoot(r.s); err != nil {
				t.Fatal(err)
			}
			claim, state, err := c.TryClaim(true)
			if err != nil || claim == nil {
				t.Fatalf("lane fixture not claimable: %+v %v", state, err)
			}
			if _, err := c.Prepare(context.Background(), claim); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Prepare error = %v, want %q", err, tc.want)
			}
			if err := c.Abort(claim, "prepare_failed"); err != nil {
				t.Fatal(err)
			}
			if got := c.Snapshot().Phase; got != "resident" {
				t.Fatalf("phase = %s", got)
			}
		})
	}
}

// TestRetirementPreparationMissingChildTranscriptStaysResident exercises a
// missing child transcript through Prepare, not only the TryClaim predicate.
func TestRetirementPreparationMissingChildTranscriptStaysResident(t *testing.T) {
	t.Parallel()
	root, _, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle delegate not claimable: %+v %v", state, err)
	}
	child := root.delegateController.residentDelegateRuntime(d.DelegateID)
	if child == nil {
		t.Fatal("resident delegate missing")
	}
	if err := os.Remove(child.TranscriptPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a missing child transcript")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

// TestRetirementPreparationMalformedDescriptorStaysResident exercises a
// corrupt durable delegate descriptor through Prepare's strict store readiness.
func TestRetirementPreparationMalformedDescriptorStaysResident(t *testing.T) {
	t.Parallel()
	root, _, c := newRetirementDelegateController(t)
	defer root.Close()
	_ = retirementIdleDelegate(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle delegate not claimable: %+v %v", state, err)
	}
	journal := filepath.Join(jobsDir(root.stateDir, root.id), "delegates.jsonl")
	original, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("{not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(journal, original, 0o600) })
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted a malformed delegate descriptor log")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

// TestRetirementPreparationUnreadableColdEvidenceStaysResident exercises a cold
// delegate whose reconstruction evidence cannot be read, through Prepare.
func TestRetirementPreparationUnreadableColdEvidenceStaysResident(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle delegate not claimable: %+v %v", state, err)
	}
	tree.mu.Lock()
	if live := tree.live[d.DelegateID]; live != nil {
		live.runtime = nil
	}
	tree.mu.Unlock()
	jobs := filepath.Join(jobsDir(root.stateDir, d.ChildSessionID), "jobs.jsonl")
	if err := os.Remove(jobs); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare(context.Background(), claim); err == nil {
		t.Fatal("preparation accepted unreadable cold reconstruction evidence")
	}
	if err := c.Abort(claim, "prepare_failed"); err != nil {
		t.Fatal(err)
	}
}

type idleRetirementRoot struct{}

func (idleRetirementRoot) AttachRetirementController(*retirement.Controller) bool { return true }
func (idleRetirementRoot) NonBlockingRetirementEvidence(bool) []RetirementBlocker { return nil }
func (idleRetirementRoot) FenceAndReadRetirementEvidence(*RetirementClaim) ([]RetirementBlocker, error) {
	return nil, nil
}
func (idleRetirementRoot) ClearRetirementFence(*RetirementClaim) {}
func (idleRetirementRoot) WakeRunnableInputAfterResidency()      {}

// newRetiringRetirementController returns a controller in the retiring phase
// (admission closed) through the real AttachRoot -> TryClaim -> Commit path.
func newRetiringRetirementController(t *testing.T) *RetirementController {
	t.Helper()
	c, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.retirementController.AttachRoot(idleRetirementRoot{}); err != nil {
		t.Fatal(err)
	}
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("TryClaim = %v, %v", claim, err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	return c
}

func hasRetirementBlocker(blockers []RetirementBlocker, category string) bool {
	return slices.ContainsFunc(blockers, func(b RetirementBlocker) bool { return b.Category == category })
}

func hasRetirementBlockerFor(blockers []RetirementBlocker, category, sessionID string) bool {
	return slices.ContainsFunc(blockers, func(b RetirementBlocker) bool { return b.Category == category && b.SessionID == sessionID })
}

func TestRetirementSettledBlockerIsNotReportedAsCurrent(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()

	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	root.mu.Lock()
	root.inbox.ReflectClientInput(nil)
	root.mu.Unlock()

	if snap := c.Snapshot(); hasRetirementBlocker(snap.Blockers, "input") {
		t.Fatalf("settled input blocker still reported as current: %+v", snap.Blockers)
	}
}

func TestRetirementEarlyReturnDoesNotPresentResolvedBlocker(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	root.mu.Lock()
	root.inbox.ReflectClientInput(nil)
	root.mu.Unlock()

	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if hasRetirementBlocker(snapshot.Blockers, "input") {
		t.Fatalf("early return re-presented a resolved obligation: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlocker(snapshot.Blockers, "turn") {
		t.Fatalf("early return dropped the live obligation: %+v", snapshot.Blockers)
	}
}

func TestRetirementEarlyReturnDoesNotLeakPreviousRootRefusal(t *testing.T) {
	t.Parallel()
	first := newQueuePersistTestSession(t, t.TempDir())
	defer first.Close()
	c := retirementEvidenceController(t, first)

	first.mu.Lock()
	first.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	first.mu.Unlock()
	claim, state, err := c.TryClaim(true)
	if err != nil || claim != nil {
		t.Fatalf("queued input did not refuse the claim: claim=%v err=%v state=%+v", claim, err, state)
	}
	if !hasRetirementBlocker(state.Blockers, "input") {
		t.Fatalf("refusal lost the queued-input blocker: %+v", state)
	}

	second := newQueuePersistTestSession(t, t.TempDir())
	defer second.Close()
	if err := c.AttachRoot(second); err != nil {
		t.Fatal(err)
	}

	release, err := c.BeginMutation(second.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if hasRetirementBlocker(snapshot.Blockers, "input") {
		t.Fatalf("previous root's refusal leaked into the new root: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlocker(snapshot.Blockers, "turn") {
		t.Fatalf("new root's live obligation missing: %+v", snapshot.Blockers)
	}
	for _, blocker := range snapshot.Blockers {
		if blocker.SessionID == first.ID() {
			t.Fatalf("snapshot presents an obligation owned by the previous root: %+v", snapshot.Blockers)
		}
	}
}

func TestRetirementEarlyReturnReportsFreshNonLeaseObligation(t *testing.T) {
	t.Parallel()
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	c := retirementEvidenceController(t, root)

	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	root.mu.Lock()
	root.inbox.ReflectClientInput([]queuedInput{{ID: "held", Text: "held input"}})
	root.mu.Unlock()

	claim, snapshot, err := c.TryClaim(true)
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if claim != nil {
		t.Fatalf("early return admitted a claim: %+v", snapshot)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "input", root.ID()) {
		t.Fatalf("early return dropped the fresh non-lease obligation: %+v", snapshot.Blockers)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "turn", root.ID()) {
		t.Fatalf("early return dropped the live lease: %+v", snapshot.Blockers)
	}
}

func TestRetirementNonBlockingEvidenceFailsClosedOnOwnerContention(t *testing.T) {
	t.Parallel()
	root, tree, c := newRetirementDelegateController(t)
	defer root.Close()

	release, err := c.BeginMutation(root.ID(), "turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	tree.mu.Lock()
	_, snapshot, err := c.TryClaim(true)
	tree.mu.Unlock()
	if err != nil {
		t.Fatalf("early-return claim: %v", err)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "delegate", root.ID()) {
		t.Fatalf("owner contention reported the tree clear: %+v", snapshot.Blockers)
	}
	for _, blocker := range snapshot.Blockers {
		if blocker.Category == "delegate" && blocker.DelegateID != "" {
			t.Fatalf("placeholder named a delegate it never read: %+v", snapshot.Blockers)
		}
	}
}

type retirementAckClock struct {
	*agenttest.FakeClock
	mu      sync.Mutex
	arms    chan time.Duration
	disarms chan struct{}
	timers  []*retirementAckTimer
}

func newRetirementAckClock() *retirementAckClock {
	return &retirementAckClock{
		FakeClock: agenttest.NewFakeClock(),
		arms:      make(chan time.Duration, 32),
		disarms:   make(chan struct{}, 32),
	}
}

func (c *retirementAckClock) NewTimer(d time.Duration) clock.Timer {
	tm := &retirementAckTimer{clk: c, c: make(chan time.Time, 1)}
	c.mu.Lock()
	c.timers = append(c.timers, tm)
	c.mu.Unlock()
	c.arms <- d
	return tm
}

func (c *retirementAckClock) fire(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	if len(c.timers) == 0 {
		c.mu.Unlock()
		t.Fatal("fire with no timer created")
	}
	tm := c.timers[len(c.timers)-1]
	c.mu.Unlock()
	select {
	case tm.c <- c.Now():
	case <-time.After(10 * time.Second):
		t.Fatal("timer channel never drained; Run is not selecting on it")
	}
}

func (c *retirementAckClock) awaitArm(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-c.arms:
		return d
	case <-time.After(10 * time.Second):
		t.Fatal("no timer arm observed")
		return 0
	}
}

type retirementAckTimer struct {
	clk *retirementAckClock
	c   chan time.Time
}

func (t *retirementAckTimer) C() <-chan time.Time        { return t.c }
func (t *retirementAckTimer) Reset(d time.Duration) bool { t.clk.arms <- d; return true }
func (t *retirementAckTimer) Stop() bool                 { t.clk.disarms <- struct{}{}; return true }

type retirementRunHarness struct {
	ctrl  *RetirementController
	calls chan *RetirementClaim
	done  chan error
}

func startRetirementRun(t *testing.T, ctrl *RetirementController, consume func(context.Context, *RetirementClaim) error) *retirementRunHarness {
	t.Helper()
	h := &retirementRunHarness{
		ctrl:  ctrl,
		calls: make(chan *RetirementClaim, 8),
		done:  make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		h.done <- ctrl.Run(ctx, func(runCtx context.Context, claim *RetirementClaim) error {
			h.calls <- claim
			return consume(runCtx, claim)
		}, nil)
	}()
	return h
}

func (h *retirementRunHarness) awaitCall(t *testing.T) *RetirementClaim {
	t.Helper()
	select {
	case c := <-h.calls:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("retire consumer not called")
		return nil
	}
}

func (h *retirementRunHarness) awaitPhase(t *testing.T, phase string) {
	t.Helper()
	testwait.Until(t, "retirement phase "+phase, func() bool {
		return h.ctrl.Snapshot().Phase == phase
	})
}

func commitClaim(ctrl *RetirementController) func(context.Context, *RetirementClaim) error {
	return func(ctx context.Context, claim *RetirementClaim) error {
		if _, err := ctrl.Prepare(ctx, claim); err != nil {
			_ = ctrl.Abort(claim, "prepare_failed")
			return err
		}
		return ctrl.Commit(claim)
	}
}

func TestRetirementTimerPreparationFailureRearmsFreshInterval(t *testing.T) {
	t.Parallel()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	calls := 0
	consume := func(runCtx context.Context, claim *RetirementClaim) error {
		calls++
		if calls == 1 {
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := ctrl.Prepare(canceled, claim); err == nil {
				t.Errorf("Prepare with a canceled context must fail")
			}
			if err := ctrl.Abort(claim, "prepare_failed"); err != nil {
				t.Errorf("Abort: %v", err)
			}
			return errors.New("prepare failed")
		}
		if _, err := ctrl.Prepare(runCtx, claim); err != nil {
			return err
		}
		return ctrl.Commit(claim)
	}
	h := startRetirementRun(t, ctrl, consume)
	root := newQueuePersistTestSession(t, t.TempDir())
	if err := h.ctrl.AttachRoot(root); err != nil {
		t.Fatalf("AttachRoot: %v", err)
	}
	clk.awaitArm(t)

	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("re-arm after preparation failure = %v, want a fresh full 1h interval", d)
	}
	if got := h.ctrl.Snapshot().Failure; got != "prepare_failed" {
		t.Fatalf("failure = %q, want prepare_failed recorded", got)
	}

	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
	if calls != 2 {
		t.Fatalf("consumer calls = %d, want 2", calls)
	}
}

func TestRetirementExternalClaimFencesEvidence(t *testing.T) {
	t.Parallel()
	c, _ := newAckRetirementController(t)
	blocked := []RetirementBlocker{{Category: "turn"}}
	if err := c.AttachExternalRoot(nil, func() []RetirementBlocker {
		if _, err := c.BeginMutation("", "input"); !errors.Is(err, ErrRetirementUnavailable) {
			t.Fatalf("mutation during evidence: %v", err)
		}
		return blocked
	}); err != nil {
		t.Fatal(err)
	}
	if snapshot := c.Snapshot(); len(snapshot.Blockers) != 0 {
		t.Fatalf("snapshot before claim: %+v", snapshot)
	}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, blocked) {
		t.Fatalf("blocked claim = %p, %+v, %v", claim, snapshot, err)
	}
	blocked = nil
	release, err := c.BeginMutation("", "input")
	if err != nil {
		t.Fatal(err)
	}
	if claim, _, err := c.TryClaim(true); err != nil || claim != nil {
		t.Fatalf("claim during mutation = %p, %v", claim, err)
	}
	release()
	claim, _, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("idle claim = %p, %v", claim, err)
	}
	if _, err := c.Prepare(t.Context(), claim); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("native preparation of a sessionless claim: %v", err)
	}
	if err := c.Abort(claim, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("commit after abort: %v", err)
	}
}

func TestRetirementExternalClaimIncludesSessionEvidence(t *testing.T) {
	t.Parallel()
	c, _ := newAckRetirementController(t)
	root := newQueuePersistTestSession(t, t.TempDir())
	defer root.Close()
	root.getOrCreateGoalStore().Set("finish the job", time.Now())
	if err := c.AttachExternalRoot(root, func() []RetirementBlocker {
		return []RetirementBlocker{{Category: "turn", SessionID: root.ID()}}
	}); err != nil {
		t.Fatal(err)
	}
	want := []RetirementBlocker{{Category: "autonomous", SessionID: root.ID()}, {Category: "turn", SessionID: root.ID()}}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, want) {
		t.Fatalf("combined evidence = %p, %+v, %v", claim, snapshot, err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	if claim, snapshot, err := c.TryClaim(true); err != nil || claim != nil || !reflect.DeepEqual(snapshot.Blockers, want[:1]) {
		t.Fatalf("native evidence = %p, %+v, %v", claim, snapshot, err)
	}
}

func newAckRetirementController(t *testing.T) (*RetirementController, *retirementAckClock) {
	t.Helper()
	clk := newRetirementAckClock()
	ctrl, err := NewRetirementController(time.Hour, clk)
	if err != nil {
		t.Fatalf("NewRetirementController: %v", err)
	}
	return ctrl, clk
}

func TestRetirementTimerCommitsExternalClaimWithoutSession(t *testing.T) {
	t.Parallel()
	ctrl, clk := newAckRetirementController(t)
	h := startRetirementRun(t, ctrl, func(_ context.Context, claim *RetirementClaim) error {
		return ctrl.Commit(claim)
	})
	if err := ctrl.AttachExternalRoot(nil, func() []RetirementBlocker { return nil }); err != nil {
		t.Fatal(err)
	}
	if d := clk.awaitArm(t); d != time.Hour {
		t.Fatalf("first arm = %v", d)
	}
	clk.Advance(time.Hour)
	clk.fire(t)
	h.awaitCall(t)
	h.awaitPhase(t, "retiring")
}
