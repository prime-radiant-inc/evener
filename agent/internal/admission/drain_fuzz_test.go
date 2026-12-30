//go:build evenerfuzz

package admission

import (
	"strings"
	"testing"
)

func FuzzLfSelectDrainNextAction(f *testing.F) {
	// Seeds hitting distinct ladder rungs.
	f.Add(uint8(0), false, "queued", 0, 0, true, false, false) // queued wins
	f.Add(uint8(1), false, "", 2, 0, true, false, false)       // queued via images
	f.Add(uint8(1), false, "", 0, 0, true, false, false)       // notification
	f.Add(uint8(1), false, "", 0, 0, false, false, false)      // goal gate eligible
	f.Add(uint8(1), true, "", 0, 0, false, false, false)       // already deferred
	f.Add(uint8(2), false, "", 0, 0, true, false, false)       // no back-to-back notifications
	f.Add(uint8(2), true, "", 0, 0, false, false, false)       // deferred after a notification
	f.Add(uint8(1), false, "", 0, 0, true, true, false)        // the steering carrier is queued input: outranks the notification
	f.Add(uint8(1), false, "", 0, 0, true, false, true)        // parked steering: no autonomous turn, idle
	f.Add(uint8(0), false, "queued", 0, 0, true, false, true)  // parked steering still runs a queued message
	f.Add(uint8(1), false, "", 0, 1, true, false, false)       // queued via a skill-only entry: outranks the notification
	f.Add(uint8(1), false, "", 0, 1, false, false, false)      // skill-only entry runs instead of the goal gate

	f.Fuzz(func(t *testing.T, kindSel uint8, haveDeferredCont bool,
		queuedText string, queuedImages, queuedSkills int, notificationsPending bool, queuedCarrier bool, steeringParked bool) {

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
			SteeringParked:       steeringParked,
		}

		action, skip := SelectDrainNextAction(in)

		// Determinism.
		if a2, s2 := SelectDrainNextAction(in); a2 != action || s2 != skip {
			t.Fatalf("nondeterministic: (%v,%v) vs (%v,%v)", action, skip, a2, s2)
		}
		wantSkip := in.RanNotification || in.HaveDeferredCont || in.SteeringParked
		if skip != wantSkip {
			t.Fatalf("skipGoalGate=%v want %v (%+v)", skip, wantSkip, in)
		}

		hasQueued := strings.TrimSpace(queuedText) != "" || queuedImages > 0 || queuedSkills > 0 || queuedCarrier

		// A notification can run next even when the goal gate folds before it.
		var want DrainAction
		switch {
		case hasQueued:
			want = RunQueued
		case in.SteeringParked:
			want = GoIdle
		case !in.RanNotification && in.NotificationsPending:
			want = RunNotification
		case !wantSkip:
			want = ArmGoalGate
		case in.HaveDeferredCont:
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
		case RunNotification:
			// A notification is never selected right after a notification turn, and
			// only when one is actually pending.
			if in.RanNotification || !in.NotificationsPending {
				t.Fatalf("RunNotification with RanNotification=%v pending=%v", in.RanNotification, in.NotificationsPending)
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
		case RunDeferredContInline:
			if !in.HaveDeferredCont {
				t.Fatalf("RunDeferredContInline without a deferred continuation: %+v", in)
			}
		case GoIdle:
		default:
			t.Fatalf("invalid action %v", action)
		}
		if action != want {
			t.Fatalf("action=%v want %v (%+v skip=%v)", action, want, in, skip)
		}
	})
}
