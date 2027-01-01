//go:build evenerfuzz

package admission

import (
	"strings"
	"testing"
)

func FuzzLfSelectDrainNextAction(f *testing.F) {
	// Seeds hitting distinct ladder rungs.
	f.Add(uint8(0), false, "queued", 0, 0, true, false, false, false, false, false, false) // queued wins
	f.Add(uint8(1), false, "", 2, 0, true, false, false, false, false, false, false)       // queued via images
	f.Add(uint8(1), false, "", 0, 0, true, false, false, false, false, false, false)       // notification
	f.Add(uint8(1), false, "", 0, 0, false, false, false, false, false, false, false)      // goal gate eligible
	f.Add(uint8(1), true, "", 0, 0, false, false, false, false, false, false, false)       // already deferred
	f.Add(uint8(2), false, "", 0, 0, true, false, false, false, false, false, false)       // no back-to-back notifications
	f.Add(uint8(2), true, "", 0, 0, false, false, false, false, false, false, false)       // deferred after a notification
	f.Add(uint8(1), false, "", 0, 0, true, true, false, false, false, false, false)        // the steering carrier is queued input: outranks the notification
	f.Add(uint8(1), false, "", 0, 0, true, false, true, false, false, false, false)        // parked steering: no autonomous turn, idle
	f.Add(uint8(0), false, "queued", 0, 0, true, false, true, false, false, false, false)  // parked steering still runs a queued message
	f.Add(uint8(1), false, "", 0, 1, true, false, false, false, false, false, false)       // queued via a skill-only entry: outranks the notification
	f.Add(uint8(1), false, "", 0, 1, false, false, false, false, false, false, false)      // skill-only entry runs instead of the goal gate
	// Seeds covering the remaining drain facts and permission rungs.
	f.Add(uint8(2), false, "", 0, 0, false, false, false, false, false, false, false)     // notification turn may hold the goal on quiet yield
	f.Add(uint8(0), true, "", 0, 0, true, false, false, false, false, false, false)       // notification before a deferred continuation may hold the goal
	f.Add(uint8(0), true, "", 0, 0, false, false, false, false, true, false, false)       // awaited answer drives delegate attention and blocks quiet yield
	f.Add(uint8(0), true, "", 0, 0, false, false, false, false, false, true, false)       // hook stop drives delegate attention and blocks quiet yield
	f.Add(uint8(0), true, "", 0, 0, false, false, false, false, false, false, true)       // accepted start allows quiet yield and blocks inline continuation
	f.Add(uint8(0), false, "", 0, 0, true, false, false, true, false, false, false)       // unanswered ask holds notifications and delegate attention
	f.Add(uint8(0), true, "", 0, 0, true, false, false, false, true, false, false)        // awaited answer notification action runs ahead of deferred continuation
	f.Add(uint8(0), true, "", 0, 0, false, false, false, true, false, false, false)       // unanswered ask blocks quiet yield with deferred continuation
	f.Add(uint8(0), true, "", 0, 0, false, false, true, false, false, false, false)       // parked steering blocks quiet yield with deferred continuation
	f.Add(uint8(0), true, "queued", 0, 0, true, false, false, false, false, false, false) // queued entry preempts tail permissions

	f.Fuzz(func(t *testing.T, kindSel uint8, haveDeferredCont bool,
		queuedText string, queuedImages, queuedSkills int, notificationsPending bool, queuedCarrier bool, steeringParked bool,
		awaiting, awaitingAnswer, hookStoppedInput, startWaiting bool) {

		// A claim can only contain real slices. Keep the full count domain for
		// the independent oracle without allocating a fuzzer-controlled size.
		entry := Input[string]{Text: queuedText, SteeringCarrier: queuedCarrier}
		if queuedImages > 0 {
			entry.Images = []string{"image"}
		}
		if queuedSkills > 0 {
			entry.SkillNames = []string{"skill"}
		}
		// The corpus cycles through user input, continuation, notification and delegate attention.
		in := DrainInputs{
			RanNotification:      kindSel%4 == 2,
			HaveDeferredCont:     haveDeferredCont,
			Queued:               entry.Runnable(),
			NotificationsPending: notificationsPending,
			Awaiting:             awaiting,
			AwaitingAnswer:       awaitingAnswer,
			HookStoppedInput:     hookStoppedInput,
			SteeringParked:       steeringParked,
			StartWaiting:         startWaiting,
		}

		decision := SelectDrainNextAction(in)
		action, skip := decision.Action, decision.SkipGoalGate

		// Determinism.
		if again := SelectDrainNextAction(in); again != decision {
			t.Fatalf("nondeterministic: %+v vs %+v", decision, again)
		}
		wantSkip := in.RanNotification || in.HaveDeferredCont || in.Awaiting || in.AwaitingAnswer || in.SteeringParked
		if !in.Queued && (in.StartWaiting || in.HookStoppedInput) {
			wantSkip = true
		}
		if skip != wantSkip {
			t.Fatalf("skipGoalGate=%v want %v (%+v)", skip, wantSkip, in)
		}

		hasQueued := strings.TrimSpace(queuedText) != "" || queuedImages > 0 || queuedSkills > 0 || queuedCarrier

		// A notification can run next even when the goal gate folds before it.
		var want DrainAction
		switch {
		case hasQueued:
			want = RunQueued
		case in.Awaiting || in.StartWaiting || in.HookStoppedInput || in.SteeringParked:
			want = GoIdle
		case !in.RanNotification && in.NotificationsPending:
			want = RunNotification
		case !wantSkip:
			want = ArmGoalGate
		case in.HaveDeferredCont && !in.AwaitingAnswer:
			want = RunDeferredContInline
		default:
			want = GoIdle
		}

		// Per-action invariants (independent of the recomputation above).
		switch action {
		case RunQueued:
			if !hasQueued {
				t.Fatalf("RunQueued without queued input: %+v", in)
			}
			if decision.HoldGoalOnQuietYield || decision.DriveDelegateAttention || decision.RunContinuationInline {
				t.Fatalf("RunQueued with tail permissions: %+v", decision)
			}
		case RunNotification:
			// A notification is never selected right after a notification turn, and
			// only when one is actually pending.
			if in.RanNotification || !in.NotificationsPending {
				t.Fatalf("RunNotification with RanNotification=%v pending=%v", in.RanNotification, in.NotificationsPending)
			}
			if decision.DriveDelegateAttention || decision.RunContinuationInline {
				t.Fatalf("RunNotification with delegate or inline permissions: %+v", decision)
			}
		case ArmGoalGate:
			// The gate arms only when it is eligible: not after a notification turn
			// and not while a continuation is already deferred.
			if skip {
				t.Fatalf("ArmGoalGate while skipGoalGate: %+v", in)
			}
			if in.RanNotification || in.HaveDeferredCont {
				t.Fatalf("ArmGoalGate with RanNotification=%v deferred=%v", in.RanNotification, in.HaveDeferredCont)
			}
			if decision.HoldGoalOnQuietYield || !decision.DriveDelegateAttention || !decision.RunContinuationInline {
				t.Fatalf("ArmGoalGate permissions: %+v", decision)
			}
		case RunDeferredContInline:
			if !in.HaveDeferredCont {
				t.Fatalf("RunDeferredContInline without a deferred continuation: %+v", in)
			}
			if !decision.RunContinuationInline {
				t.Fatalf("RunDeferredContInline without inline permission: %+v", decision)
			}
		case GoIdle:
			if decision.RunContinuationInline {
				t.Fatalf("GoIdle with inline continuation permission: %+v", decision)
			}
		default:
			t.Fatalf("invalid action %v", action)
		}
		if decision.HoldGoalOnQuietYield {
			if action == RunQueued || !skip || in.Awaiting || in.AwaitingAnswer || in.HookStoppedInput || in.SteeringParked {
				t.Fatalf("HoldGoalOnQuietYield with %+v decision=%+v", in, decision)
			}
		}
		if decision.DriveDelegateAttention {
			if action == RunQueued || in.RanNotification || action == RunNotification || in.Awaiting || in.SteeringParked {
				t.Fatalf("DriveDelegateAttention with %+v decision=%+v", in, decision)
			}
		}
		if decision.RunContinuationInline && action != ArmGoalGate && action != RunDeferredContInline {
			t.Fatalf("RunContinuationInline with %+v decision=%+v", in, decision)
		}
		if got, wantConsults := in.ConsultsNotifications(), !in.Queued && !in.Awaiting && !in.RanNotification; got != wantConsults {
			t.Fatalf("ConsultsNotifications()=%v want %v (%+v)", got, wantConsults, in)
		}
		if action != want {
			t.Fatalf("action=%v want %v (%+v skip=%v)", action, want, in, skip)
		}
	})
}
