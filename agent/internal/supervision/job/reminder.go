package job

import (
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// GoalHold mirrors the session's parked goal across all of its shell jobs.
type GoalHold struct {
	active bool
	since  time.Time
	epoch  uint64
}

// Sync orders updates that arrive outside the session lock. Even a duplicate
// park advances the epoch, but only a transition needs a timer reconciliation.
func (h *GoalHold) Sync(active bool, epoch uint64, now func() time.Time) (time.Time, bool) {
	if epoch == 0 || epoch < h.epoch {
		return time.Time{}, false
	}
	h.epoch = epoch
	if h.active == active {
		return time.Time{}, false
	}
	at := now()
	h.active = active
	if active {
		h.since = at
	} else {
		h.since = time.Time{}
	}
	return at, true
}

// Reminders tracks the independent silence and parked-goal budgets of one run.
type Reminders struct {
	silence reminderBudget
	goal    reminderBudget
}

type reminderBudget struct {
	sent int
	last time.Time
}

func (b reminderBudget) capped() bool {
	return b.sent >= delivery.LongRunningJobMaxRemindersPerStretch
}

func (b reminderBudget) next(anchor time.Time) time.Time {
	if b.sent > 0 {
		anchor = b.last
	}
	return anchor.Add(delivery.LongRunningJobSilenceInterval)
}

// ResetOnOutput reports whether the timer needs reconciliation. A printing
// shell must eventually release a parked goal, so only output that ends a
// fully exhausted silent stretch restores the check-in budget.
func (s *Reminders) ResetOnOutput() bool {
	if s.silence.sent == 0 {
		return false
	}
	if s.silence.capped() {
		s.goal = reminderBudget{}
	}
	s.silence = reminderBudget{}
	return true
}

// ReminderRun borrows a run's record and counters under the manager lock.
// A terminal run is also transitioning, as are runs being stopped or finalized.
type ReminderRun struct {
	Record        *jobstore.JobRecord
	State         *Reminders
	SessionID     string
	Hold          GoalHold
	Terminal      bool
	Transitioning bool
}

func (r ReminderRun) liveShell() bool {
	return r.Record != nil && r.Record.Type == jobstore.JobShell && !r.Terminal
}

// GuaranteesWake reports whether the owner can park a goal without a watch.
func (r ReminderRun) GuaranteesWake() bool {
	return OwnedShell(r.Record, r.SessionID) && r.willWake()
}

func (r ReminderRun) willWake() bool {
	// Only background and promoted shells owe an owner completion. Once
	// transitioning they still owe it even if both budgets are exhausted.
	return r.Record.Background && (r.Transitioning ||
		(!r.Terminal && !r.State.silence.capped() && !r.State.goal.capped()))
}

func (r ReminderRun) silenceDue() (time.Time, bool) {
	if !r.liveShell() || r.State.silence.capped() {
		return time.Time{}, false
	}
	return r.State.silence.next(delivery.LongRunningJobLastOutput(r.Record)), true
}

func (r ReminderRun) goalDue() (time.Time, bool) {
	if !r.Hold.active || r.Transitioning || !r.GuaranteesWake() {
		return time.Time{}, false
	}
	anchor := r.Hold.since
	if r.Record.StartedAt.After(anchor) {
		anchor = r.Record.StartedAt
	}
	return r.State.goal.next(anchor), true
}

// Earliest includes both of this run's deadlines in the manager's next alarm.
func (r ReminderRun) Earliest(earliest time.Time) time.Time {
	if due, ok := r.silenceDue(); ok && (earliest.IsZero() || due.Before(earliest)) {
		earliest = due
	}
	if due, ok := r.goalDue(); ok && (earliest.IsZero() || due.Before(earliest)) {
		earliest = due
	}
	return earliest
}

// ReminderDecision distinguishes a new reminder from one that may be carried
// forward when the manager replaces an undelivered notice.
type ReminderDecision struct {
	Fired       bool
	StillSilent bool
	GoalHold    bool
	Final       bool
}

// Fire charges both due budgets at the actual alarm time. One silence notice
// also serves as a check-in if the job can still sustain a parked goal.
func (r ReminderRun) Fire(now time.Time) ReminderDecision {
	if !r.liveShell() {
		return ReminderDecision{}
	}
	silenceAt, silenceOK := r.silenceDue()
	silenceFired := silenceOK && !now.Before(silenceAt)
	goalAt, goalOK := r.goalDue()
	goalFired := goalOK && !now.Before(goalAt)
	s := r.State
	if !silenceFired && !goalFired {
		if s.silence.sent == 0 && (!r.Hold.active || s.goal.sent == 0) {
			return ReminderDecision{}
		}
		return ReminderDecision{StillSilent: true, GoalHold: s.silence.sent == 0, Final: s.silence.capped()}
	}
	if silenceFired {
		s.silence.sent++
		s.silence.last = now
	}
	if goalFired || (silenceFired && r.Hold.active && r.willWake()) {
		s.goal.sent++
		s.goal.last = now
	}
	return ReminderDecision{Fired: true, GoalHold: !silenceFired, Final: silenceFired && s.silence.capped()}
}

// Revalidate checks the queued snapshot at delivery. Output invalidates a
// silence notice, but does not invalidate an ongoing parked-goal check-in.
func (r ReminderRun) Revalidate(snap delivery.SilentReminderSnapshot) (keep, final bool) {
	if !r.liveShell() {
		return false, false
	}
	if snap.GoalHold {
		return r.Hold.active && r.State.goal.sent > 0, false
	}
	if r.State.silence.sent == 0 || !delivery.LongRunningJobLastOutput(r.Record).Equal(delivery.LongRunningJobLastOutput(snap.Rec)) {
		return false, false
	}
	return true, r.State.silence.capped()
}
