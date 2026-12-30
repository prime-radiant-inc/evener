package hub

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// confirmedStoppedResumeFixture establishes durable confirmed-stopped authority
// for one session and registers an in-flight explicit Resume on it, so
// forceStopThread's top-level confirmedStoppedWithoutClaim shortcut is actually
// reachable.
func confirmedStoppedResumeFixture(t *testing.T) (*hubcore.ResumeLocks, string, *hubcore.ActiveResume) {
	t.Helper()
	locks := hubcore.NewResumeLocks()
	sessionID := hubtest.SessionID(t)
	finish := beginForceStopRecoveryForTest(t, locks, []string{sessionID}, sessionID)
	if err := locks.ConfirmForceStop(sessionID); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID}, map[string]uint64{sessionID: locks.RecoveryState(sessionID).Epoch})
	if err != nil {
		t.Fatal(err)
	}
	return locks, sessionID, active
}

// TestForceStopConfirmedStoppedValidatesIdentityBeforeCancelingResume pins that
// the confirmed-stopped shortcut's stopResumes branch does not cancel an
// in-flight Resume inside confirmedStoppedWithoutClaim before the caller
// validates a caller-rendered daemon identity. A force stop addressed to a
// daemon that no longer exists must be refused without aborting the Resume.
func TestForceStopConfirmedStoppedValidatesIdentityBeforeCancelingResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, sessionID, active := confirmedStoppedResumeFixture(t)
		stale := appwire.DaemonIdentity{Ref: "local:" + sessionID, PID: 4242, StartedAt: "2000-01-01T00:00:00Z", Generation: "stale-generation"}
		cfg := hubcore.WebConfig{
			RunDir:      t.TempDir(),
			ResumeLocks: locks,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				t.Error("confirmed-stopped force stop reached process control")
				return nil, errors.New("unexpected process control")
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID, ExpectedDaemon: &stale}, nil)
		}()
		synctest.Wait()
		select {
		case err := <-stopped:
			if err == nil {
				t.Fatal("force stop with a stale daemon identity succeeded against a confirmed-stopped session")
			}
		default:
			active.Complete(nil)
			<-stopped
			t.Fatal("force stop canceled the in-flight Resume before validating the caller's daemon identity")
		}
		if active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume before validating the caller's daemon identity")
		}
		if !locks.HasActiveResume([]string{sessionID}) {
			t.Fatal("force stop removed the in-flight Resume")
		}
	})
}

// TestForceStopConfirmedStoppedRechecksIdentityBeforeCancelingResume pins the
// remaining identity window: the caller validates a caller-rendered daemon
// identity before the confirmed-stopped shortcut, but a replacement claim can
// appear between that validation and the shortcut's cancellation. The shortcut
// must recheck the current rendezvous identity immediately before
// cancelActiveResumes, so the stale request is refused without aborting the
// in-flight Resume it can no longer address.
func TestForceStopConfirmedStoppedRechecksIdentityBeforeCancelingResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, sessionID, active := confirmedStoppedResumeFixture(t)
		runDir := t.TempDir()
		resident := rendezvous.Entry{
			PID: 4301, SessionID: sessionID, ThreadID: sessionID, WorkspaceRef: "local:" + sessionID,
			Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc", StartedAt: time.Now(),
		}
		writeRendezvous(t, runDir, resident)
		expected := daemonIdentity(resident)
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// The caller's identity validation sees the resident it was rendered
		// from; the replacement claim appears before the shortcut's
		// cancellation, on the shortcut's first deletion check.
		original := deletionTargetState
		calls := 0
		deletionTargetState = func(s *hubcore.DeletionStore, ref, threadID string) (hubcore.DeletionState, bool) {
			calls++
			if calls == 2 {
				if err := rendezvous.Remove(runDir, resident.PID); err != nil {
					t.Errorf("remove resident claim: %v", err)
				}
				replacement := resident
				replacement.PID = 4302
				replacement.StartedAt = resident.StartedAt.Add(time.Second)
				if _, err := rendezvous.Write(runDir, replacement); err != nil {
					t.Errorf("write replacement claim: %v", err)
				}
			}
			return original(s, ref, threadID)
		}
		defer func() { deletionTargetState = original }()
		cfg := hubcore.WebConfig{
			RunDir:        runDir,
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				t.Error("replacement-claim force stop reached process control")
				return nil, errors.New("unexpected process control")
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID, ExpectedDaemon: &expected}, nil)
		}()
		synctest.Wait()
		select {
		case err := <-stopped:
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
				t.Fatalf("stale force stop error = %v, want conflict", err)
			}
		default:
			active.Complete(nil)
			<-stopped
			t.Fatal("force stop canceled the in-flight Resume before rechecking the current daemon identity")
		}
		if active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume before rechecking the current daemon identity")
		}
		if !locks.HasActiveResume([]string{sessionID}) {
			t.Fatal("force stop removed the in-flight Resume")
		}
		active.Complete(nil)
	})
}

func deletedLocalSessionStore(t *testing.T, id string) *hubcore.DeletionStore {
	t.Helper()
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectID := filepath.Base(hubtest.ProjectDir(t, t.TempDir(), "deleted"))
	if _, err := store.Begin(projectID, []hubcore.DeletionTarget{{Ref: "local:" + id, ThreadID: id}}); err != nil {
		t.Fatal(err)
	}
	return store
}

// TestForceStopConfirmedStoppedValidatesDeletionBeforeCancelingResume pins the
// same rule through the caller's deletion fence: a force stop naming a
// deleted target must be refused before the confirmed-stopped shortcut's
// stopResumes branch aborts the in-flight Resume.
func TestForceStopConfirmedStoppedValidatesDeletionBeforeCancelingResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, sessionID, active := confirmedStoppedResumeFixture(t)
		store := deletedLocalSessionStore(t, sessionID)
		cfg := hubcore.WebConfig{
			RunDir:        t.TempDir(),
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				t.Error("deleted-target force stop reached process control")
				return nil, errors.New("unexpected process control")
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		synctest.Wait()
		select {
		case err := <-stopped:
			if err == nil {
				t.Fatal("force stop against a deleted target succeeded")
			}
		default:
			active.Complete(nil)
			<-stopped
			t.Fatal("force stop canceled the in-flight Resume before validating the deletion fence")
		}
		if active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume before validating the deletion fence")
		}
	})
}

// TestForceStopConfirmedStoppedValidatesSiblingDeletionBeforeCancelingResume
// pins the same deletion check inside the confirmed-stopped helper itself: the
// request names a live alias, but a sibling alias in the same ownership group
// is deleted. The helper's own per-alias deletion check runs before it cancels
// the in-flight Resume, so a refused request does not abort it.
func TestForceStopConfirmedStoppedValidatesSiblingDeletionBeforeCancelingResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		stable, current := hubtest.SessionID(t), hubtest.SessionID(t)
		finish := beginForceStopRecoveryForTest(t, locks, []string{stable, current}, current)
		if err := locks.ConfirmForceStop(current); err != nil {
			t.Fatal(err)
		}
		finish.Finish(true)
		epochs := map[string]uint64{
			stable:  locks.RecoveryState(stable).Epoch,
			current: locks.RecoveryState(current).Epoch,
		}
		active, err := locks.RegisterResume(t.Context(), stable, []string{stable, current}, epochs)
		if err != nil {
			t.Fatal(err)
		}
		store := deletedLocalSessionStore(t, current)
		cfg := hubcore.WebConfig{
			RunDir:        t.TempDir(),
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				t.Error("sibling-deleted force stop reached process control")
				return nil, errors.New("unexpected process control")
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			// The request names the live alias; only the sibling is deleted.
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + stable}, nil)
		}()
		synctest.Wait()
		select {
		case err := <-stopped:
			if err == nil {
				t.Fatal("force stop with a deleted sibling alias succeeded")
			}
		default:
			active.Complete(nil)
			<-stopped
			t.Fatal("force stop canceled the in-flight Resume before validating a deleted sibling alias")
		}
		if active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume before validating a deleted sibling alias")
		}
	})
}

// TestForceStopConfirmedStoppedValidatesDeletionUnderReservationBeforeCancelingResume
// pins the remaining ordering gap: a deletion published between the
// pre-cancellation deletion check and the authoritative re-check must still be
// refused before the in-flight Resume is aborted. The free-reservation path
// takes the per-alias reservations first, so its re-check is final and runs
// before cancelActiveResumes; a request that will be refused never cancels the
// Resume it can no longer address.
func TestForceStopConfirmedStoppedValidatesDeletionUnderReservationBeforeCancelingResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks, sessionID, active := confirmedStoppedResumeFixture(t)
		original := deletionTargetState
		calls := 0
		// The caller's deletion check and the helper's pre-check pass; the
		// deletion is published before the final validation under the reservation.
		deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
			calls++
			return hubcore.DeletionStateDeleting, calls > 2
		}
		defer func() { deletionTargetState = original }()
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg := hubcore.WebConfig{
			RunDir:        t.TempDir(),
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				t.Error("deletion-racing force stop reached process control")
				return nil, errors.New("unexpected process control")
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		// Let force stop reach its cancellation and deletion validation. A
		// cancel-then-validate order blocks here waiting for the Resume handler;
		// the reservation-first order returns before canceling at all.
		synctest.Wait()
		// Complete cancels the operation context itself, so sample it first.
		canceledBeforeComplete := active.Context().Err() != nil
		active.Complete(nil)
		if err := <-stopped; err == nil {
			t.Fatal("force stop with a racing deletion succeeded")
		}
		if canceledBeforeComplete {
			t.Fatal("force stop canceled the in-flight Resume before the final deletion validation under its reservation")
		}
	})
}

// TestForceStopConfirmedStoppedRefusalKeepsResumeCompletionValid pins the
// refusal window in
// TestForceStopConfirmedStoppedRechecksIdentityBeforeCancelingResume: the
// shortcut's BeginForceStop installs a fence before the under-fence identity
// recheck, writing each alias's LastRecoverySequence while publishing no
// admission epoch. A request refused there by a replacement claim must call
// Reject, which restores the prior LastRecoverySequence and leaves Epoch
// unchanged. The in-flight Resume the refusal preserves was admitted under that
// epoch, so its ExplicitResumeCompleted must still clear the durable resume
// requirement after the Resume succeeds against the replacement daemon. A
// refusal that canceled nothing must be epoch-neutral and sequence-neutral.
func TestForceStopConfirmedStoppedRefusalKeepsResumeCompletionValid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stateRoot := t.TempDir()
		locks, err := hubcore.NewPersistentResumeLocks(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		sessionID := hubtest.SessionID(t)
		finish := beginForceStopRecoveryForTest(t, locks, []string{sessionID}, sessionID)
		if err := locks.ConfirmForceStop(sessionID); err != nil {
			t.Fatal(err)
		}
		finish.Finish(true)
		resumeEpoch := locks.RecoveryState(sessionID).Epoch
		active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID}, map[string]uint64{sessionID: resumeEpoch})
		if err != nil {
			t.Fatal(err)
		}
		runDir := t.TempDir()
		// A connection established before the shortcut's fence captured this
		// sequence; a refusal that canceled nothing must not leave it stale.
		connection := locks.RecoverySequence()
		resident := rendezvous.Entry{
			PID: 4301, SessionID: sessionID, ThreadID: sessionID, WorkspaceRef: "local:" + sessionID,
			Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc", StartedAt: time.Now(),
		}
		writeRendezvous(t, runDir, resident)
		expected := daemonIdentity(resident)
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// The caller's identity validation sees the resident it was rendered
		// from; the replacement claim appears on the shortcut's first deletion
		// check, after the admission fence has written each alias's
		// LastRecoverySequence without publishing an admission epoch.
		original := deletionTargetState
		calls := 0
		deletionTargetState = func(s *hubcore.DeletionStore, ref, threadID string) (hubcore.DeletionState, bool) {
			calls++
			if calls == 2 {
				if err := rendezvous.Remove(runDir, resident.PID); err != nil {
					t.Errorf("remove resident claim: %v", err)
				}
				replacement := resident
				replacement.PID = 4302
				replacement.StartedAt = resident.StartedAt.Add(time.Second)
				if _, err := rendezvous.Write(runDir, replacement); err != nil {
					t.Errorf("write replacement claim: %v", err)
				}
			}
			return original(s, ref, threadID)
		}
		defer func() { deletionTargetState = original }()
		cfg := hubcore.WebConfig{
			RunDir:        runDir,
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				t.Error("refused force stop reached process control")
				return nil, errors.New("unexpected process control")
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID, ExpectedDaemon: &expected}, nil)
		}()
		synctest.Wait()
		select {
		case err := <-stopped:
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
				t.Fatalf("stale force stop error = %v, want conflict", err)
			}
		default:
			active.Complete(nil)
			<-stopped
			t.Fatal("force stop canceled the in-flight Resume before rechecking the current daemon identity")
		}
		if active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume it refused to address")
		}
		if got := locks.RecoveryState(sessionID).Epoch; got != resumeEpoch {
			t.Fatalf("refused force stop advanced the recovery admission epoch: got %d, want %d", got, resumeEpoch)
		}
		if got := locks.RecoveryState(sessionID).LastRecoverySequence; got > connection {
			t.Fatalf("refused force stop left the connection-level sequence advanced: got %d, connection captured %d", got, connection)
		}
		// The in-flight Resume finishes against the replacement daemon exactly
		// as resumeThread's defer does after a successful launch.
		active.Complete(nil)
		if err := locks.ExplicitResumeCompleted(sessionID, resumeEpoch); err != nil {
			t.Fatal(err)
		}
		state := locks.RecoveryState(sessionID)
		if state.ResumeRequired {
			t.Fatal("completed in-flight Resume left the resume requirement set: the refusal was not epoch-neutral")
		}
		if state.ResumeSessionID != "" {
			t.Fatalf("completed in-flight Resume left recovery authority %q set", state.ResumeSessionID)
		}
		reloaded, err := hubcore.NewPersistentResumeLocks(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.RecoveryState(sessionID).ResumeRequired {
			t.Fatal("completed in-flight Resume left the durable resume requirement set: the refusal was not epoch-neutral")
		}
	})
}

// TestConfirmedStoppedHandoffRefusedAfterUncanceledDrainRollsBackFence pins
// the confirmed-stopped shortcut's post-drain returns:
// checkConfirmedStoppedWithoutClaim installs its own admission fence, whose
// BeginForceStop writes each alias's LastRecoverySequence without publishing an
// admission epoch. After cancelActiveResumes it must honor the drain's canceled
// result and call Reject — restoring the prior LastRecoverySequence — so any
// refusal, and the {stopped:false} claim handoff whose caller installs its own
// fence next, leaves every alias's Epoch and LastRecoverySequence unchanged
// when the drain canceled nothing. Reachability: confirmed-stopped durable
// authority plus a resident claim hands the request to the verified-process
// path, a deletion published in the handoff window refuses it under the main
// path's reservations, and the refused request must not persist the shortcut's
// sequence write, which would stale connections admitted before it.
func TestConfirmedStoppedHandoffRefusedAfterUncanceledDrainRollsBackFence(t *testing.T) {
	locks := hubcore.NewResumeLocks()
	sessionID := hubtest.SessionID(t)
	finish := beginForceStopRecoveryForTest(t, locks, []string{sessionID}, sessionID)
	if err := locks.ConfirmForceStop(sessionID); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	// No Resume is active, so the shortcut's drain cancels nothing. The
	// resident claim keeps the shortcut from proving the no-op and hands the
	// request to the verified-process path instead.
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: sessionID, StartedAt: time.Now()})
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	original := deletionTargetState
	calls := 0
	// The request's entry fence check and every shortcut check pass — the
	// entry fence (call 1), the shortcut's pre-cancellation check (call 2),
	// its check under the reservations (call 3), and its check under the
	// acquired aliases (call 4). The deletion publishes in the handoff
	// window, so the main path's reservation check (call 5) refuses.
	deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
		calls++
		return hubcore.DeletionStateDeleting, calls > 4
	}
	defer func() { deletionTargetState = original }()
	var events []string
	cfg := hubcore.WebConfig{RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
		DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
			events = append(events, "open")
			return &forceStopProcess{events: &events}, nil
		})}
	before := locks.RecoveryState(sessionID)
	stopped := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
	if stopped == nil {
		t.Fatal("force stop with a deletion published in the handoff window succeeded")
	}
	if !isTargetDeletedError(stopped) {
		t.Fatalf("force stop error = %v, want the target-deleted refusal", stopped)
	}
	if !slices.Contains(events, "open") {
		t.Fatal("the shortcut did not hand off to the verified-process path: the refusal came from the shortcut itself")
	}
	if after := locks.RecoveryState(sessionID); after != before {
		t.Fatalf("refused force stop left the shortcut's admission fence applied: before=%+v, after=%+v", before, after)
	}
	if slices.Contains(events, "kill") {
		t.Fatalf("a refused force stop reached process control: %v", events)
	}
}

// TestConfirmedStoppedShortcutChecksEveryAliasDeletionFence is the Medium
// regression: the confirmed-stopped shortcut must recheck the deletion fence
// for every resolved alias of the ownership group, not only for the session id
// the request named. A deletion record for another alias in the same group was
// bypassed and the request reported success.
func TestConfirmedStoppedShortcutChecksEveryAliasDeletionFence(t *testing.T) {
	stable, current := hubtest.SessionID(t), hubtest.SessionID(t)
	store := deletedLocalSessionStore(t, current)
	locks := hubcore.NewResumeLocks()
	finish := beginForceStopRecoveryForTest(t, locks, []string{stable, current}, current)
	if err := locks.ConfirmForceStop(current); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	cfg := hubcore.WebConfig{
		RunDir:        t.TempDir(),
		ResumeLocks:   locks,
		DeletionStore: store,
		DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
			t.Error("confirmed-stopped Stop attempted process control")
			return nil, errors.New("unexpected process control")
		}),
	}
	err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + stable}, nil)
	if err == nil {
		t.Fatal("confirmed-stopped shortcut bypassed the deletion fence of another alias in the group")
	}
	if !isTargetDeletedError(err) {
		t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
	}
}

// TestConfirmedStoppedShutdownHoldsReservationsAcrossFinalChecksAndSuccess
// stages the trace the fresh RoboRev review reported at
// app_force_stop.go:517: that the confirmed-stopped shutdown path
// (stopResumes=false) skips the alias reservations and then invalidates
// admission unsynchronized, so a concurrent Resume could register and launch
// between the final checks and shutdown success. The no-op is paused inside
// exactly that window here — blocked at the under-reservation deletion
// recheck, after acquiring every resolved alias — and the registration must
// not be able to land in the window: RegisterResume parks on the held
// reservations and re-admits on the post-decision snapshot the invalidation
// publishes while they are still held. The window is closed by the
// !reservationsHeld reacquisition immediately before the final checks, which
// runs for the shutdown path precisely because the tryLock above it is gated
// on stopResumes.
func TestConfirmedStoppedShutdownHoldsReservationsAcrossFinalChecksAndSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		sessionID, workspaceID := hubtest.SessionID(t), hubtest.SessionID(t)
		group := []string{sessionID, workspaceID}
		slices.Sort(group)
		finish := beginForceStopRecoveryForTest(t, locks, group, sessionID)
		if err := locks.ConfirmForceStop(sessionID); err != nil {
			t.Fatal(err)
		}
		finish.Finish(true)
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// Pause the no-op at the under-reservation deletion recheck — the
		// first final check after the resolved aliases are reserved — so the
		// checks-to-success window is observably open while it waits.
		entered, release := make(chan struct{}), make(chan struct{})
		blocked := false
		original := deletionTargetState
		defer func() { deletionTargetState = original }()
		deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
			if !blocked {
				blocked = true
				close(entered)
				<-release
			}
			return "", false
		}
		cfg := hubcore.WebConfig{RunDir: t.TempDir(), ResumeLocks: locks, DeletionStore: store}
		epochs := make(map[string]uint64, len(group))
		for _, alias := range group {
			epochs[alias] = locks.RecoveryState(alias).Epoch
		}
		type noopResult struct {
			stopped bool
			err     error
		}
		noop := make(chan noopResult, 1)
		go func() {
			stopped, err := confirmedStoppedWithoutClaim(t.Context(), cfg, sessionID, false, nil)
			noop <- noopResult{stopped: stopped, err: err}
		}()
		<-entered // the no-op holds every resolved alias inside its final-check window
		registered := make(chan error, 1)
		go func() {
			_, err := locks.RegisterResume(t.Context(), sessionID, group, epochs)
			registered <- err
		}()
		synctest.Wait() // the registration is parked on the held reservations
		close(release)
		result := <-noop
		if result.err != nil {
			t.Fatalf("confirmed-stopped no-op: %v", result.err)
		}
		if !result.stopped {
			t.Fatal("the parked registration leaked into the no-op's final checks; shutdown was not proven stopped")
		}
		if err := <-registered; !errors.Is(err, hubcore.ErrResumeInvalidated) {
			t.Fatalf("registration attempting to land in the checks-to-success window = %v, want ErrResumeInvalidated", err)
		}
		// The decision was published under the reservations: a fresh
		// admission snapshot may register and launch afterwards.
		fresh := make(map[string]uint64, len(group))
		for _, alias := range group {
			fresh[alias] = locks.RecoveryState(alias).Epoch
		}
		active, err := locks.RegisterResume(t.Context(), sessionID, group, fresh)
		if err != nil {
			t.Fatal(err)
		}
		if err := active.AcquireOwnership(t.Context()); err != nil {
			t.Fatal(err)
		}
		active.ReleaseOwnership()
		active.Complete(nil)
	})
}
