package hub

import (
	"context"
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

// TestForceStopValidatesDeletionUnderReservationBeforeCancelingResume pins the
// same ordering invariant on the verified-process path that
// TestForceStopConfirmedStoppedValidatesDeletionUnderReservationBeforeCancelingResume
// pins on the confirmed-stopped shortcut: a deletion published after the
// request's entry fence check must be refused before the in-flight Resume that
// registered during process discovery is canceled. The per-alias reservations
// are taken before cancelActiveResumes whenever they are free, and the deletion
// re-check under them is final, because deletion publication takes the same
// reservations.
func TestForceStopValidatesDeletionUnderReservationBeforeCancelingResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir, sessionID := t.TempDir(), hubtest.SessionID(t)
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: sessionID, StartedAt: time.Now()})
		original := deletionTargetState
		calls := 0
		// The request's entry deletion check passes; the deletion is published
		// before the validation that runs under the alias reservations.
		deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
			calls++
			return hubcore.DeletionStateDeleting, calls > 1
		}
		defer func() { deletionTargetState = original }()
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		resumed := make(chan *hubcore.ActiveResume, 1)
		var events []string
		cfg := hubcore.WebConfig{
			RunDir:        runDir,
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				events = append(events, "open")
				// A Resume registers while force stop's process discovery is
				// running — the window cancelActiveResumes exists to close.
				active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID}, map[string]uint64{sessionID: locks.RecoveryState(sessionID).Epoch})
				if err != nil {
					return nil, err
				}
				resumed <- active
				return &forceStopProcess{events: &events}, nil
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		// Let force stop reach its cancellation and deletion validation. A
		// cancel-then-validate order blocks here waiting for the Resume handler
		// with the Resume already aborted; the reservation-first order refuses
		// the request under its reservations before canceling at all.
		synctest.Wait()
		active := <-resumed
		select {
		case err := <-stopped:
			if err == nil {
				t.Fatal("force stop with a racing deletion succeeded")
			}
			if !isTargetDeletedError(err) {
				t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
			}
		default:
			active.Complete(nil)
			<-stopped
			t.Fatal("force stop canceled the in-flight Resume before validating the racing deletion")
		}
		if active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume before validating the racing deletion")
		}
		if slices.Contains(events, "kill") {
			t.Fatalf("a refused force stop reached process control: %v", events)
		}
	})
}

// TestForceStopValidatesDeletionUnderReservationFallback mirrors the
// cancel-then-acquire fallback: when an in-flight launch already holds an alias
// reservation, deletion publication is blocked by that launch itself, so the
// request cancels, drains, acquires, and only then re-checks the deletion
// authoritatively — and must still refuse rather than report success.
func TestForceStopValidatesDeletionUnderReservationFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir, sessionID := t.TempDir(), hubtest.SessionID(t)
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: sessionID, StartedAt: time.Now()})
		original := deletionTargetState
		calls := 0
		// The stub is alias-aware: it reports the deletion only when the alias
		// the fence names is the one being queried, so a check that skips an
		// alias cannot observe the fence through another alias's answer.
		deletionTargetState = func(_ *hubcore.DeletionStore, _, threadID string) (hubcore.DeletionState, bool) {
			calls++
			return hubcore.DeletionStateDeleting, calls > 1 && threadID == sessionID
		}
		defer func() { deletionTargetState = original }()
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		allowCleanup, cleaned := make(chan struct{}), make(chan struct{})
		var events []string
		cfg := hubcore.WebConfig{
			RunDir:        runDir,
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				events = append(events, "open")
				active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID}, map[string]uint64{sessionID: locks.RecoveryState(sessionID).Epoch})
				if err != nil {
					return nil, err
				}
				// Hold the alias reservation the way an in-flight launch does,
				// so the force stop's TryLock falls back to cancel-then-acquire.
				locks.For(sessionID).Lock()
				go func() {
					<-active.Context().Done()
					<-allowCleanup
					locks.For(sessionID).Unlock()
					close(cleaned)
					active.Complete(nil)
				}()
				return &forceStopProcess{events: &events}, nil
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		synctest.Wait()
		select {
		case err := <-stopped:
			t.Fatalf("force stop returned before the raced launch released ownership: %v", err)
		default:
		}
		close(allowCleanup)
		<-cleaned
		if err := <-stopped; err == nil {
			t.Fatal("force stop with a racing deletion succeeded")
		} else if !isTargetDeletedError(err) {
			t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
		}
		if slices.Contains(events, "kill") {
			t.Fatalf("a refused force stop reached process control: %v", events)
		}
	})
}

// TestForceStopValidatesSiblingDeletionUnderReservationFallback pins the
// sibling-alias half of the fallback: the persisted fence names ONLY the
// sibling alias while a held reservation forces cancel-then-acquire. A
// post-acquisition re-check that queries only the requested alias bypasses
// the fence and kills the daemon, so the re-check must loop over every alias
// the way the reservationsHeld branch and confirmedStoppedWithoutClaim do.
func TestForceStopValidatesSiblingDeletionUnderReservationFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir, sessionID, siblingID := t.TempDir(), hubtest.SessionID(t), hubtest.SessionID(t)
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: siblingID, StartedAt: time.Now()})
		original := deletionTargetState
		// The fence names only the sibling alias; the requested alias is never
		// deleted, so the request's entry fence check passes.
		deletionTargetState = func(_ *hubcore.DeletionStore, _, threadID string) (hubcore.DeletionState, bool) {
			return hubcore.DeletionStateDeleting, threadID == siblingID
		}
		defer func() { deletionTargetState = original }()
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		allowCleanup, cleaned := make(chan struct{}), make(chan struct{})
		var events []string
		cfg := hubcore.WebConfig{
			RunDir:        runDir,
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				events = append(events, "open")
				active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID}, map[string]uint64{sessionID: locks.RecoveryState(sessionID).Epoch})
				if err != nil {
					return nil, err
				}
				// Hold the requested alias's reservation the way an in-flight
				// launch does, so the force stop's TryLock falls back to
				// cancel-then-acquire.
				locks.For(sessionID).Lock()
				go func() {
					<-active.Context().Done()
					<-allowCleanup
					locks.For(sessionID).Unlock()
					close(cleaned)
					active.Complete(nil)
				}()
				return &forceStopProcess{events: &events}, nil
			}),
		}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		synctest.Wait()
		select {
		case err := <-stopped:
			t.Fatalf("force stop returned before the raced launch released ownership: %v", err)
		default:
		}
		close(allowCleanup)
		<-cleaned
		if err := <-stopped; err == nil {
			t.Fatal("force stop with a sibling-alias deletion fence succeeded")
		} else if !isTargetDeletedError(err) {
			t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
		}
		if slices.Contains(events, "kill") {
			t.Fatalf("a refused force stop reached process control: %v", events)
		}
	})
}

// TestForceStopValidatesSiblingDeletionBeforeCancelingActiveResume pins the
// entry-drain half of the ordering invariant: the top-level Stop must not
// cancel an already-active Resume before discovering the full alias group and
// consulting every sibling alias's deletion fence. Every ownership alias of the
// Resume the drain would cancel is validated before the abort, under the
// per-alias reservations whenever they are free.
func TestForceStopValidatesSiblingDeletionBeforeCancelingActiveResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir := t.TempDir()
		sessionID, siblingID := hubtest.SessionID(t), hubtest.SessionID(t)
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: siblingID, StartedAt: time.Now()})
		original := deletionTargetState
		// The fence names only the sibling alias, so the request's entry check
		// on the requested alias passes.
		deletionTargetState = func(_ *hubcore.DeletionStore, _, threadID string) (hubcore.DeletionState, bool) {
			return hubcore.DeletionStateDeleting, threadID == siblingID
		}
		defer func() { deletionTargetState = original }()
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// A Resume on the full ownership group is already active when the
		// request arrives — the Resume the entry drain would abort before the
		// sibling fence is ever consulted.
		active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID, siblingID}, map[string]uint64{
			sessionID: locks.RecoveryState(sessionID).Epoch,
			siblingID: locks.RecoveryState(siblingID).Epoch,
		})
		if err != nil {
			t.Fatal(err)
		}
		var events []string
		cfg := hubcore.WebConfig{
			RunDir:        runDir,
			ResumeLocks:   locks,
			DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				events = append(events, "open")
				return &forceStopProcess{events: &events}, nil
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
				t.Fatal("force stop with a sibling-alias deletion fence succeeded")
			}
			if !isTargetDeletedError(err) {
				t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
			}
		default:
			// A handler still draining the canceled Resume means the request
			// aborted the Resume before the sibling fence refused it.
			active.Complete(nil)
			<-stopped
			t.Fatal("force stop canceled the in-flight Resume before validating the sibling deletion fence")
		}
		if active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume before validating the sibling deletion fence")
		}
		active.Complete(nil)
		if len(events) != 0 {
			t.Fatalf("a refused force stop reached process control: %v", events)
		}
	})
}

// TestForceStopRefusedAfterUncanceledDrainRollsBackFence pins the fence
// rollback after the post-ownership refusals: a refusal after BeginForceStop
// and cancelActiveResumes rejects the fence when the drain canceled no Resume,
// so Epoch and LastRecoverySequence advance only for a drain that actually
// canceled a Resume. A drain that stopped nothing leaves the refusal
// admission-neutral, the way the pre-cancellation refusals are.
func TestForceStopRefusedAfterUncanceledDrainRollsBackFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir, sessionID := t.TempDir(), hubtest.SessionID(t)
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: sessionID, StartedAt: time.Now()})
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		original := deletionTargetState
		calls := 0
		// The request's entry fence check passes; the deletion record is
		// published before the post-ownership re-validation that refuses.
		deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
			calls++
			return hubcore.DeletionStateDeleting, calls > 1
		}
		defer func() { deletionTargetState = original }()
		var events []string
		cfg := hubcore.WebConfig{RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				events = append(events, "open")
				return &forceStopProcess{events: &events}, nil
			})}
		before := locks.RecoveryState(sessionID)
		// Hold the alias reservation the way an unrelated action does, so the
		// request's TryLock falls back to cancel-then-acquire and the deletion
		// validation runs only after ownership. No Resume is active, so the
		// drain below the fence cancels nothing.
		locks.For(sessionID).Lock()
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		synctest.Wait() // the request is waiting for the held reservation
		locks.For(sessionID).Unlock()
		err = <-stopped
		if err == nil {
			t.Fatal("force stop with a racing deletion succeeded")
		}
		if !isTargetDeletedError(err) {
			t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
		}
		if after := locks.RecoveryState(sessionID); after != before {
			t.Fatalf("refused force stop left the admission fence applied: before=%+v, after=%+v", before, after)
		}
		if slices.Contains(events, "kill") {
			t.Fatalf("a refused force stop reached process control: %v", events)
		}
	})
}

// TestForceStopEntryDrainDefersWhenAnotherActionHoldsAReservation pins the
// entry drain's deferral: a Resume between its registration and reacquiring its
// alias locks holds nothing, and an unrelated action holds one of the drain
// group's reservations, so the entry drain cannot take the group's reservations
// and must not cancel the Resume. The deletion is published while that
// reservation is held, after the entry-drain check; the entry drain defers the
// cancellation to the main path, whose deletion recheck refuses the request
// before it cancels the Resume.
func TestForceStopEntryDrainDefersWhenAnotherActionHoldsAReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir := t.TempDir()
		sessionID, siblingID := hubtest.SessionID(t), hubtest.SessionID(t)
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: siblingID, StartedAt: time.Now()})
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// A Resume on the full ownership group is already active when the
		// request arrives, and its registration has released the alias
		// reservations it took — the state between registration and
		// reacquiring them, where it holds nothing.
		active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID, siblingID}, map[string]uint64{
			sessionID: locks.RecoveryState(sessionID).Epoch,
			siblingID: locks.RecoveryState(siblingID).Epoch,
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-active.Context().Done()
			active.Complete(nil)
		}()
		original := deletionTargetState
		checked, published := make(chan struct{}), make(chan struct{})
		defer func() { deletionTargetState = original }()
		deletionTargetState = func(_ *hubcore.DeletionStore, _, threadID string) (hubcore.DeletionState, bool) {
			if threadID != siblingID {
				return hubcore.DeletionStateDeleting, false
			}
			select {
			case <-checked:
			default:
				// The sibling alias's fence is consulted without its
				// reservation held: report the pre-publication state while
				// the holder publishes the record under the reservation it
				// still holds, the way a deletion's publication window does.
				close(checked)
				<-published
				return hubcore.DeletionStateDeleting, false
			}
			return hubcore.DeletionStateDeleting, true
		}
		var events []string
		cfg := hubcore.WebConfig{RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				events = append(events, "open")
				return &forceStopProcess{events: &events}, nil
			})}
		// Another action holds the sibling alias's reservation across the
		// publication, so the entry drain's TryLock falls back.
		locks.For(siblingID).Lock()
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		<-checked // the entry-drain check has read the sibling alias
		publishedWhileResumeLive := active.Context().Err() == nil
		locks.For(siblingID).Unlock()
		close(published)
		err = <-stopped
		if err == nil {
			t.Fatal("force stop with a deletion published before its cancellation succeeded")
		}
		if !isTargetDeletedError(err) {
			t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
		}
		if publishedWhileResumeLive && active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume although the deletion record refusing the request was published while the Resume was still live")
		}
		if slices.Contains(events, "kill") {
			t.Fatalf("a refused force stop reached process control: %v", events)
		}
	})
}

// TestForceStopDeferredEntryDrainKeepsSiblingDeletionFenceCoverage pins the
// group coverage the deferred entry drain must keep: the active Resume's
// ownership group may contain aliases the daemon entry does not claim, so a
// deletion record that publishes on such an alias after the entry check must
// still refuse the request at the main path's deletion recheck before the main
// path cancels the Resume the record addresses.
func TestForceStopDeferredEntryDrainKeepsSiblingDeletionFenceCoverage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir := t.TempDir()
		sessionID, entryThreadID, groupAliasID := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: entryThreadID, StartedAt: time.Now()})
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// The active Resume's group contains an alias the daemon entry does
		// not claim, so only the entry drain's group check, and the deferred
		// revalidation behind it, can see the record naming that alias.
		active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID, groupAliasID}, map[string]uint64{
			sessionID:    locks.RecoveryState(sessionID).Epoch,
			groupAliasID: locks.RecoveryState(groupAliasID).Epoch,
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-active.Context().Done()
			active.Complete(nil)
		}()
		original := deletionTargetState
		calls := 0
		defer func() { deletionTargetState = original }()
		deletionTargetState = func(_ *hubcore.DeletionStore, _, threadID string) (hubcore.DeletionState, bool) {
			if threadID != groupAliasID {
				return hubcore.DeletionStateDeleting, false
			}
			calls++
			// The record publishes on the group alias after the request's
			// entry-drain check has read it.
			return hubcore.DeletionStateDeleting, calls > 1
		}
		var events []string
		cfg := hubcore.WebConfig{RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				events = append(events, "open")
				return &forceStopProcess{events: &events}, nil
			})}
		// Another action holds the group alias's reservation, so the entry
		// drain's TryLock falls back.
		locks.For(groupAliasID).Lock()
		defer locks.For(groupAliasID).Unlock()
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		err = <-stopped
		if err == nil {
			t.Fatal("force stop succeeded although a deletion record naming the active Resume's alias was published")
		}
		if !isTargetDeletedError(err) {
			t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
		}
		if active.Context().Err() != nil {
			t.Fatal("force stop canceled the in-flight Resume before the group-alias deletion record refused it")
		}
		if slices.Contains(events, "kill") {
			t.Fatalf("a refused force stop reached process control: %v", events)
		}
	})
}

// TestForceStopEntryDrainStillAbortsLaunchHeldReservations pins the gate the
// deferral must not overreach: a Resume that provably holds its own alias
// reservations blocks deletion publication across the cancellation itself, so
// its group's unsynchronized entry check stays final and the drain keeps its
// place before process discovery. A deletion published after that check
// refuses the request at the revalidation, and the abort must already have
// happened — deferring a launch-held drain would let discovery race the
// in-flight launch it is about to kill.
func TestForceStopEntryDrainStillAbortsLaunchHeldReservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir := t.TempDir()
		sessionID, siblingID := hubtest.SessionID(t), hubtest.SessionID(t)
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: siblingID, StartedAt: time.Now()})
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID, siblingID}, map[string]uint64{
			sessionID: locks.RecoveryState(sessionID).Epoch,
			siblingID: locks.RecoveryState(siblingID).Epoch,
		})
		if err != nil {
			t.Fatal(err)
		}
		// The Resume has reacquired its alias reservations, the way a launch
		// holds them across its claim.
		if err := active.AcquireOwnership(t.Context()); err != nil {
			t.Fatal(err)
		}
		go func() {
			<-active.Context().Done()
			active.ReleaseOwnership()
			active.Complete(nil)
		}()
		original := deletionTargetState
		calls := 0
		defer func() { deletionTargetState = original }()
		deletionTargetState = func(_ *hubcore.DeletionStore, _, threadID string) (hubcore.DeletionState, bool) {
			if threadID != siblingID {
				return hubcore.DeletionStateDeleting, false
			}
			calls++
			return hubcore.DeletionStateDeleting, calls > 1
		}
		var events []string
		cfg := hubcore.WebConfig{RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				events = append(events, "open")
				if active.Context().Err() == nil {
					t.Error("process discovery ran before the launch-held Resume was aborted")
				}
				return &forceStopProcess{events: &events}, nil
			})}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		err = <-stopped
		if err == nil {
			t.Fatal("force stop with a deletion published after the entry check succeeded")
		}
		if !isTargetDeletedError(err) {
			t.Fatalf("force stop error = %v, want the target-deleted refusal", err)
		}
		if active.Context().Err() == nil {
			t.Fatal("the entry drain deferred the abort of a Resume that provably held its own reservations")
		}
		if slices.Contains(events, "kill") {
			t.Fatalf("a refused force stop reached process control: %v", events)
		}
	})
}

// killPauseProcess pauses the force-stop signal inside Kill: the request has
// already passed its final deletion-fence check and committed recovery
// authority, so a test can stage a deletion publication between the check and
// the signal — exactly the window the deletion-fence reservations must close.
type killPauseProcess struct {
	events  *[]string
	atKill  chan struct{}
	proceed chan struct{}
}

func (p *killPauseProcess) Kill() error {
	close(p.atKill)
	<-p.proceed
	*p.events = append(*p.events, "kill")
	return nil
}

func (p *killPauseProcess) Wait(context.Context) error {
	*p.events = append(*p.events, "wait")
	return nil
}

func (p *killPauseProcess) Close() error {
	*p.events = append(*p.events, "close")
	return nil
}

// TestForceStopReservesDeletionFenceAliasesThroughProcessControl is the Medium
// RoboRev reported against the deletion-fence reservations on PR 1392 head
// b8cb9c3 (cmd/evener-hub/app_force_stop.go:201-220): deletionFenceAliases may
// include aliases from the entry-active Resume's ownership group that are not
// in the daemon's aliases, but only the latter were reserved, so a deletion
// could publish on an extra alias after the final fence check and race the
// force-stop signal. The request is paused inside its process-control
// operation here — past the final fence check, before the signal takes
// effect — while a deletion publication takes the group alias's reservation
// the way a real publication does. The request must reserve the complete
// deduplicated deletion-fence set across that window: the group alias's
// reservation is held while the signal is about to fire, so the publication
// cannot make its record visible until the request has finished.
func TestForceStopReservesDeletionFenceAliasesThroughProcessControl(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locks := hubcore.NewResumeLocks()
		runDir := t.TempDir()
		sessionID, entryThreadID, groupAliasID := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
		// The daemon entry claims only sessionID and entryThreadID, while the
		// entry-active Resume's ownership group adds groupAliasID: the request
		// resolves a deletion-fence set of three aliases but a daemon alias
		// set of two, and the group alias is the extra one only the fence
		// check consults.
		writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: sessionID, ThreadID: entryThreadID, StartedAt: time.Now()})
		store, err := hubcore.NewDeletionStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID, groupAliasID}, map[string]uint64{
			sessionID:    locks.RecoveryState(sessionID).Epoch,
			groupAliasID: locks.RecoveryState(groupAliasID).Epoch,
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-active.Context().Done()
			active.Complete(nil)
		}()
		// The deletion record becomes visible on the group alias only once
		// the racing publication has taken the alias's reservation, the way a
		// real publication does.
		published := make(chan struct{})
		original := deletionTargetState
		defer func() { deletionTargetState = original }()
		deletionTargetState = func(_ *hubcore.DeletionStore, _, threadID string) (hubcore.DeletionState, bool) {
			select {
			case <-published:
				return hubcore.DeletionStateDeleting, threadID == groupAliasID
			default:
				return hubcore.DeletionStateDeleting, false
			}
		}
		atKill, proceed := make(chan struct{}), make(chan struct{})
		var events []string
		process := &killPauseProcess{events: &events, atKill: atKill, proceed: proceed}
		cfg := hubcore.WebConfig{RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
			DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
				return process, nil
			})}
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		<-atKill // the request has passed the final fence check; the signal is about to take effect
		// The complete deduplicated deletion-fence set must be reserved across
		// the authoritative recheck and this operation: the group alias's
		// reservation is held by the request now.
		extraReserved := false
		if locks.For(groupAliasID).TryLock() {
			locks.For(groupAliasID).Unlock()
		} else {
			extraReserved = true
		}
		// A deletion publication takes the target alias's reservation before
		// its record becomes visible.
		publication := make(chan struct{})
		go func() {
			locks.For(groupAliasID).Lock()
			close(published)
			locks.For(groupAliasID).Unlock()
			close(publication)
		}()
		synctest.Wait() // the publication completes inside the window or parks on the held reservation
		visibleBeforeSignal := false
		select {
		case <-published:
			visibleBeforeSignal = true
		default:
		}
		close(proceed)
		err = <-stopped
		<-publication
		if !extraReserved {
			t.Fatal("force stop reached process control without reserving the entry-active Resume's group alias from its deletion-fence set")
		}
		if visibleBeforeSignal {
			t.Fatal("a deletion record became visible on the ownership-group alias between the final fence check and the force-stop signal")
		}
		if err != nil {
			t.Fatalf("force stop refused although the deletion could not publish inside the window: %v", err)
		}
	})
}
