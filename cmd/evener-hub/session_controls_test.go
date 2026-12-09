package hub

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
)

func TestManagerApprovalClosedUnionAndRealOwner(t *testing.T) {
	for _, raw := range []string{`{}`, `{"approval":null}`, `{"stop":{"ref":"local:worker"}}`, `{"approval":{"ref":"local:worker","escalationId":"esc","approve":true,"actor":{"kind":"human"}}}`} {
		var request appwire.SessionControlRequest
		if err := json.Unmarshal([]byte(raw), &request); err == nil {
			t.Fatalf("unimplemented or forged approval decoded: %s", raw)
		}
	}
	owner := &sessionOperations{cfg: hubcore.WebConfig{HubID: "hub-test"}, sources: appsource.NewRegistry()}
	result, err := owner.Control(context.Background(), appwire.SessionControlRequest{Action: "approval", Approval: &appwire.SandboxEscalationResolveParams{Ref: "local:missing", EscalationID: "esc", Approve: true}})
	if err == nil {
		t.Fatalf("missing target approval falsely succeeded: %+v", result)
	}
}

func TestSessionOperationsControl_ResumeHonorsAutomaticFlag(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	prov := &scheduleScriptedProvider{}
	f := newScheduleAdapterFixture(t, prov)
	locks := hubcore.NewResumeLocks()
	f.cfg.ResumeLocks = locks
	f.cfg.Roster = hubcore.NewRoster("", nil)
	f.operations.cfg = f.cfg

	daemon := newScheduleTestDaemon(t, f.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)
	sessID := daemon.entry.SessionID
	f.spawner.stopDaemon(sessID)
	f.cfg.Past.RefreshOne(sessID)

	finish := locks.BeginForceStop([]string{sessID})
	if _, err := locks.PersistForceStop([]string{sessID}, sessID, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	if err := locks.ConfirmForceStop(sessID); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)

	// Automatic: true must be refused with sessionRecoveryAdmissionError and leave the Force-Stop fence intact.
	if _, err := f.operations.Control(ctx, appwire.SessionControlRequest{
		Action: "resume",
		Resume: &appwire.ThreadResumeParams{Ref: "local:" + sessID, Automatic: true},
	}); !isSessionRecoveryAdmissionError(err) {
		t.Fatalf("Control(resume Automatic:true on force-stopped local) = %v, want sessionRecoveryAdmissionError", err)
	}
	if !locks.RecoveryState(sessID).ResumeRequired {
		t.Fatal("Control(resume Automatic:true) cleared local Force-Stop ResumeRequired fence")
	}

	// Without Automatic, explicit resume still clears the fence and resumes the session.
	res, err := f.operations.Control(ctx, appwire.SessionControlRequest{
		Action: "resume",
		Resume: &appwire.ThreadResumeParams{Ref: "local:" + sessID},
	})
	if err != nil || res.Resume == nil || res.Resume.Thread.ID == "" {
		t.Fatalf("Control(resume explicit) = (%+v, %v), want resumed thread", res, err)
	}
	if locks.RecoveryState(sessID).ResumeRequired {
		t.Fatal("Control(resume explicit) did not clear Force-Stop ResumeRequired fence")
	}
}
