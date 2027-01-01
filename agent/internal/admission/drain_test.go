package admission

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// A queue claim is durable. Falling through to autonomous work or idle would
// strand the claimed input, even if it only carries selections or steering.
func TestSelectDrainNextAction(t *testing.T) {
	t.Parallel()
	text := Input[string]{Text: "reply"}
	carrier := Input[string]{SteeringCarrier: true}
	image := Input[string]{Images: []string{"image"}}
	skill := Input[string]{SkillNames: []string{"review"}}
	command := Input[string]{CommandNames: []string{"status"}}
	cases := []struct {
		name string
		in   DrainInputs
		want DrainAction
		skip bool
	}{
		{"text entry while awaiting runs", DrainInputs{Awaiting: true, Queued: text.Runnable()}, RunQueued, true},
		{"carrier while awaiting runs", DrainInputs{Awaiting: true, Queued: carrier.Runnable()}, RunQueued, true},
		{"nothing queued while awaiting goes idle", DrainInputs{Awaiting: true}, GoIdle, true},
		{"notification does not run while awaiting", DrainInputs{Awaiting: true, NotificationsPending: true}, GoIdle, true},
		{"notification runs while awaiting an answer", DrainInputs{AwaitingAnswer: true, NotificationsPending: true}, RunNotification, true},
		{"awaiting an answer holds a deferred continuation", DrainInputs{AwaitingAnswer: true, HaveDeferredCont: true}, GoIdle, true},
		{"image-only entry runs", DrainInputs{Queued: image.Runnable()}, RunQueued, false},
		{"skill-only entry runs", DrainInputs{Queued: skill.Runnable()}, RunQueued, false},
		{"skill-only entry runs while awaiting", DrainInputs{Awaiting: true, Queued: skill.Runnable()}, RunQueued, true},
		{"skill-only entry outranks a notification", DrainInputs{NotificationsPending: true, Queued: Input[string]{SkillNames: []string{"a", "b"}}.Runnable()}, RunQueued, false},
		{"command-only entry runs", DrainInputs{Queued: command.Runnable()}, RunQueued, false},
		{"command-only entry runs while awaiting", DrainInputs{Awaiting: true, Queued: command.Runnable()}, RunQueued, true},
		{"command-only entry outranks a notification", DrainInputs{NotificationsPending: true, Queued: Input[string]{CommandNames: []string{"a", "b"}}.Runnable()}, RunQueued, false},
		{"command-only entry outranks a deferred continuation", DrainInputs{HaveDeferredCont: true, Queued: command.Runnable()}, RunQueued, true},
		{"queued entry runs while awaiting an answer", DrainInputs{AwaitingAnswer: true, Queued: text.Runnable()}, RunQueued, true},
		{"carrier outranks a notification", DrainInputs{NotificationsPending: true, Queued: carrier.Runnable()}, RunQueued, false},
		{"parked steering with a notification goes idle", DrainInputs{NotificationsPending: true, SteeringParked: true}, GoIdle, true},
		{"queued text runs behind parked steering", DrainInputs{Queued: text.Runnable(), SteeringParked: true}, RunQueued, true},
		{"parked steering holds a deferred continuation", DrainInputs{HaveDeferredCont: true, SteeringParked: true}, GoIdle, true},
		{"accepted start holds notifications", DrainInputs{StartWaiting: true, NotificationsPending: true}, GoIdle, true},
		{"accepted start holds a deferred continuation", DrainInputs{HaveDeferredCont: true, StartWaiting: true}, GoIdle, true},
		{"claimed input runs before an accepted start", DrainInputs{StartWaiting: true, Queued: text.Runnable()}, RunQueued, false},
		{"stopped input holds notifications", DrainInputs{HookStoppedInput: true, NotificationsPending: true}, GoIdle, true},
		{"hook stop holds a deferred continuation", DrainInputs{HaveDeferredCont: true, HookStoppedInput: true}, GoIdle, true},
		{"claimed input runs after a hook stop", DrainInputs{HookStoppedInput: true, Queued: text.Runnable()}, RunQueued, false},
		{"an unanswered ask holds a deferred continuation", DrainInputs{Awaiting: true, HaveDeferredCont: true}, GoIdle, true},
		{"notification runs ahead of a deferred continuation", DrainInputs{HaveDeferredCont: true, NotificationsPending: true}, RunNotification, true},
		{"notification runs", DrainInputs{NotificationsPending: true}, RunNotification, false},
		{"nothing pending arms the goal gate", DrainInputs{}, ArmGoalGate, false},
		{"deferred continuation runs after a notification turn", DrainInputs{RanNotification: true, HaveDeferredCont: true}, RunDeferredContInline, true},
		{"notification turn with nothing deferred goes idle", DrainInputs{RanNotification: true}, GoIdle, true},
		{"notification turn does not run another notification", DrainInputs{RanNotification: true, NotificationsPending: true}, GoIdle, true},
		{"notification turn with an awaited answer holds a deferred continuation", DrainInputs{AwaitingAnswer: true, RanNotification: true, HaveDeferredCont: true}, GoIdle, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectDrainNextAction(tc.in)
			if got.Action != tc.want || got.SkipGoalGate != tc.skip {
				t.Fatalf("SelectDrainNextAction(%+v) = (%v,%v), want (%v,%v)", tc.in, got.Action, got.SkipGoalGate, tc.want, tc.skip)
			}
		})
	}
}

func TestSelectDrainNextActionTailPermissions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                   string
		in                     DrainInputs
		holdGoalOnQuietYield   bool
		driveDelegateAttention bool
		runContinuationInline  bool
	}{
		{"goal gate permits delegate attention and inline continuation", DrainInputs{}, false, true, true},
		{"deferred continuation permits quiet yield and inline continuation", DrainInputs{HaveDeferredCont: true}, true, true, true},
		{"notification before a deferred continuation may still hold the goal", DrainInputs{HaveDeferredCont: true, NotificationsPending: true}, true, false, false},
		{"notification turn after a deferred continuation allows inline continuation", DrainInputs{RanNotification: true, HaveDeferredCont: true}, true, false, true},
		{"notification turn without deferred work may hold the goal", DrainInputs{RanNotification: true}, true, false, false},
		{"notification action does not drive delegate attention or run inline", DrainInputs{NotificationsPending: true}, false, false, false},
		{"awaited answer notification action does not drive delegate attention", DrainInputs{AwaitingAnswer: true, HaveDeferredCont: true, NotificationsPending: true}, false, false, false},
		{"queued entry preempts tail permissions", DrainInputs{HaveDeferredCont: true, Queued: true}, false, false, false},
		{"unanswered ask blocks quiet yield and delegate attention", DrainInputs{Awaiting: true, HaveDeferredCont: true}, false, false, false},
		{"unanswered ask holds notifications and delegate attention", DrainInputs{Awaiting: true, NotificationsPending: true}, false, false, false},
		{"awaited answer blocks quiet yield and inline continuation but drives delegate attention", DrainInputs{AwaitingAnswer: true, HaveDeferredCont: true}, false, true, false},
		{"hook stop blocks quiet yield and inline continuation but drives delegate attention", DrainInputs{HookStoppedInput: true, HaveDeferredCont: true}, false, true, false},
		{"hook stop drives delegate attention ahead of notifications", DrainInputs{HookStoppedInput: true, NotificationsPending: true}, false, true, false},
		{"parked steering blocks quiet yield, delegate attention, and inline continuation", DrainInputs{HaveDeferredCont: true, SteeringParked: true}, false, false, false},
		{"accepted start allows quiet yield and delegate attention but blocks inline continuation", DrainInputs{HaveDeferredCont: true, StartWaiting: true}, true, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectDrainNextAction(tc.in)
			if got.HoldGoalOnQuietYield != tc.holdGoalOnQuietYield ||
				got.DriveDelegateAttention != tc.driveDelegateAttention ||
				got.RunContinuationInline != tc.runContinuationInline {
				t.Fatalf("SelectDrainNextAction(%+v) tail permissions = (%v,%v,%v), want (%v,%v,%v)",
					tc.in, got.HoldGoalOnQuietYield, got.DriveDelegateAttention, got.RunContinuationInline,
					tc.holdGoalOnQuietYield, tc.driveDelegateAttention, tc.runContinuationInline)
			}
		})
	}
}

func TestDrainInputsConsultsNotifications(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   DrainInputs
		want bool
	}{
		{"plain turn consults", DrainInputs{}, true},
		{"awaited answer consults", DrainInputs{AwaitingAnswer: true}, true},
		{"deferred continuation consults", DrainInputs{HaveDeferredCont: true}, true},
		{"hook stop consults", DrainInputs{HookStoppedInput: true}, true},
		{"accepted start consults", DrainInputs{StartWaiting: true}, true},
		{"parked steering consults", DrainInputs{SteeringParked: true}, true},
		{"queued entry skips", DrainInputs{Queued: true}, false},
		{"queued entry while awaiting an answer skips", DrainInputs{AwaitingAnswer: true, Queued: true}, false},
		{"unanswered ask skips", DrainInputs{Awaiting: true}, false},
		{"notification turn skips", DrainInputs{RanNotification: true}, false},
		{"unanswered ask with an awaited answer skips", DrainInputs{Awaiting: true, AwaitingAnswer: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.in.ConsultsNotifications(); got != tc.want {
				t.Fatalf("DrainInputs(%+v).ConsultsNotifications() = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestSelectDrainNextActionTreatsFileOnlyQueuedInputAsQueued(t *testing.T) {
	t.Parallel()
	entry := Input[string]{Files: []schema.AttachedFile{{}}}
	in := DrainInputs{Queued: entry.Runnable(), NotificationsPending: true}
	if action := SelectDrainNextAction(in).Action; action != RunQueued {
		t.Fatalf("file-only queued input: action = %v, want RunQueued", action)
	}
	entry.Files = nil
	in.Queued = entry.Runnable()
	if action := SelectDrainNextAction(in).Action; action != RunNotification {
		t.Fatalf("empty queued input: action = %v, want RunNotification", action)
	}
}
