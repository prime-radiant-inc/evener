package admission

import "testing"

// A queue claim is durable. Falling through to autonomous work or idle would
// strand the claimed input, even if it only carries selections or steering.
func TestSelectDrainNextAction(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   DrainInputs
		want DrainAction
		skip bool
	}{
		{"text entry while awaiting runs", DrainInputs{Awaiting: true, QueuedText: "reply"}, RunQueued, true},
		{"carrier while awaiting runs", DrainInputs{Awaiting: true, QueuedCarrier: true}, RunQueued, true},
		{"nothing queued while awaiting goes idle", DrainInputs{Awaiting: true}, GoIdle, true},
		{"notification does not run while awaiting", DrainInputs{Awaiting: true, NotificationsPending: true}, GoIdle, true},
		{"notification runs while awaiting an answer", DrainInputs{AwaitingAnswer: true, NotificationsPending: true}, RunNotification, true},
		{"awaiting an answer holds a deferred continuation", DrainInputs{AwaitingAnswer: true, HaveDeferredCont: true}, GoIdle, true},
		{"image-only entry runs", DrainInputs{QueuedImages: 1}, RunQueued, false},
		{"skill-only entry runs", DrainInputs{QueuedSkills: 1}, RunQueued, false},
		{"skill-only entry runs while awaiting", DrainInputs{Awaiting: true, QueuedSkills: 1}, RunQueued, true},
		{"skill-only entry outranks a notification", DrainInputs{NotificationsPending: true, QueuedSkills: 2}, RunQueued, false},
		{"command-only entry runs", DrainInputs{QueuedCommands: 1}, RunQueued, false},
		{"command-only entry runs while awaiting", DrainInputs{Awaiting: true, QueuedCommands: 1}, RunQueued, true},
		{"command-only entry outranks a notification", DrainInputs{NotificationsPending: true, QueuedCommands: 2}, RunQueued, false},
		{"command-only entry outranks a deferred continuation", DrainInputs{HaveDeferredCont: true, QueuedCommands: 1}, RunQueued, true},
		{"carrier outranks a notification", DrainInputs{NotificationsPending: true, QueuedCarrier: true}, RunQueued, false},
		{"parked steering with a notification goes idle", DrainInputs{NotificationsPending: true, SteeringParked: true}, GoIdle, true},
		{"queued text runs behind parked steering", DrainInputs{QueuedText: "queued", SteeringParked: true}, RunQueued, true},
		{"accepted start holds notifications", DrainInputs{StartWaiting: true, NotificationsPending: true}, GoIdle, true},
		{"claimed input runs before an accepted start", DrainInputs{StartWaiting: true, QueuedText: "queued"}, RunQueued, false},
		{"stopped input holds notifications", DrainInputs{HookStoppedInput: true, NotificationsPending: true}, GoIdle, true},
		{"claimed input runs after a hook stop", DrainInputs{HookStoppedInput: true, QueuedText: "queued"}, RunQueued, false},
		{"notification runs", DrainInputs{NotificationsPending: true}, RunNotification, false},
		{"nothing pending arms the goal gate", DrainInputs{}, ArmGoalGate, false},
		{"deferred continuation runs after a notification turn", DrainInputs{RanNotification: true, HaveDeferredCont: true}, RunDeferredContInline, true},
		{"notification turn with nothing deferred goes idle", DrainInputs{RanNotification: true}, GoIdle, true},
		{"notification turn does not run another notification", DrainInputs{RanNotification: true, NotificationsPending: true}, GoIdle, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, skip := SelectDrainNextAction(tc.in)
			if got != tc.want || skip != tc.skip {
				t.Fatalf("SelectDrainNextAction(%+v) = (%v,%v), want (%v,%v)", tc.in, got, skip, tc.want, tc.skip)
			}
		})
	}
}

func TestSelectDrainNextActionTreatsFileOnlyQueuedInputAsQueued(t *testing.T) {
	t.Parallel()
	in := DrainInputs{QueuedFiles: 1, NotificationsPending: true}
	if action, _ := SelectDrainNextAction(in); action != RunQueued {
		t.Fatalf("file-only queued input: action = %v, want RunQueued", action)
	}
	in.QueuedFiles = 0
	if action, _ := SelectDrainNextAction(in); action != RunNotification {
		t.Fatalf("empty queued input: action = %v, want RunNotification", action)
	}
}
