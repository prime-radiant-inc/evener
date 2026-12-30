package watch

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCovWatchHistoryMatchesReceiver(t *testing.T) {
	t.Parallel()
	r := NewReceiver(" sess1 ", " dlg_1 ")
	delegate := Receiver{SessionID: "sess1", DelegateID: "dlg_1"}
	session := Receiver{SessionID: "sess1"}
	if !r.Matches(delegate) || r.Matches(session) || !r.Includes(delegate) || !r.Includes(session) || session.Includes(delegate) {
		t.Fatalf("wrong exact or two-shape match for %+v", r)
	}
	for _, other := range []Receiver{{SessionID: "sess2", DelegateID: "dlg_1"}, {SessionID: "sess1", DelegateID: "dlg_2"}, {}} {
		if r.Matches(other) || r.Includes(other) {
			t.Fatalf("%+v included unrelated receiver %+v", r, other)
		}
	}
}

func TestCovWatchHistoryVisibleToSession(t *testing.T) {
	t.Parallel()
	visible := VisibleTo("sess1")
	for _, tc := range []struct {
		receiver Receiver
		visible  bool
		row      string
	}{
		{Receiver{}, true, "owner"},
		{Receiver{SessionID: "sess1"}, true, "sess1"},
		{Receiver{SessionID: "sess2"}, false, "sess2"},
	} {
		if visible(tc.receiver) != tc.visible || tc.receiver.Row("owner") != tc.row {
			t.Errorf("receiver %+v: visible=%t, row=%q", tc.receiver, visible(tc.receiver), tc.receiver.Row("owner"))
		}
	}
}

// Notes can contain condition delimiters. Both live and ended rows carry the
// verbatim note separately from the flattened condition.
func TestWatchInspectResultsCarryNote(t *testing.T) {
	t.Parallel()
	const note = "check; events: [communicate]"
	live := Snapshot{
		ID: "watch_a1", Source: "self", CreatedAt: time.Unix(100, 1).UTC(),
		Condition: Condition{OutputMatch: "ready", Events: []string{"assistant.tool"}, Note: note},
	}
	detached := Snapshot{ID: "watch_a2", Target: "job_a", Detached: true}
	ended := History{
		ID: live.ID, Source: live.Source, Condition: ConditionSummary(&live.Condition), Note: note,
		EndReason: "fired", EndedAt: time.Unix(200, 2).UTC(),
	}
	got := List([]Snapshot{live, detached}, []History{ended})
	if got.Count != 2 || !slices.Equal(got.Watches, []InspectResult{detached.Inspect(), live.Inspect()}) || !slices.Equal(got.RecentWatches, []InspectResult{ended.Inspect()}) {
		t.Fatalf("list and inspect rows disagree: %+v", got)
	}
	if got.Watches[0].Watching || !got.Watches[1].Watching || got.RecentWatches[0].Watching || got.Watches[1].Note != note || got.RecentWatches[0].Note != note {
		t.Fatalf("watching state or note lost: %+v", got)
	}
}

func TestWatchCadencesCarryEventEveryAndFilter(t *testing.T) {
	t.Parallel()
	filter := &EventFilter{ToolName: "Bash", Status: "error"}
	s := Snapshot{Condition: Condition{Events: []string{"assistant.tool"}, TriggerEvery: 3, EventFilter: filter}}
	throttled := Cadence{Kind: "events", Every: 3, Filter: "tool_name=" + filter.ToolName + ", status=" + filter.Status}
	checkCadences(t, s, throttled)

	// Compare the ordered event list, count and filter without pinning the surrounding prose.
	summary := ConditionSummary(&s.Condition)
	fields := regexp.MustCompile(`\[[^]]*\]|\S+=.*|\S*\d\S*`).FindAllString(summary, -1)
	want := []string{"[" + strings.Join(s.Events, ", ") + "]", strconv.Itoa(throttled.Every), throttled.Filter}
	if !slices.Equal(fields, want) {
		t.Fatalf("condition %q has fields %q, want %q", summary, fields, want)
	}

	checkCadences(t, Snapshot{Condition: Condition{Events: s.Events}}, Cadence{Kind: "events"})
	wildcard := Condition{WildcardEvents: true, EventFilter: &EventFilter{ToolName: "Bash"}}
	checkCadences(t, Snapshot{Condition: wildcard}, Cadence{Kind: "events"})
}

func projectionAt(seconds int) time.Time {
	return time.Date(2026, 9, 12, 10, 0, seconds, 0, time.UTC)
}

func timerSnapshot(seconds int, oneShot bool) Snapshot {
	return Snapshot{
		Condition: Condition{Timer: true, TimerSeconds: seconds, OneShot: oneShot, ProgressIntervalMS: seconds * 1000},
		CreatedAt: projectionAt(0),
	}
}

func checkCadences(t *testing.T, s Snapshot, want ...Cadence) {
	t.Helper()
	if got := slices.Collect(s.Cadences); !slices.Equal(got, want) {
		t.Fatalf("cadences = %+v, want %+v", got, want)
	}
}

func TestWatchCadencesDeriveNextFireForClockCadencesOnly(t *testing.T) {
	t.Parallel()
	after := timerSnapshot(600, true)
	checkCadences(t, after, Cadence{Kind: "after", Seconds: 600, DerivedNextFireAt: projectionAt(600).Format(time.RFC3339Nano)})
	after.Clock.firedPendingEnd = true
	after.Accounting.deliveryTimes = []time.Time{projectionAt(600)}
	checkCadences(t, after, Cadence{Kind: "after", Seconds: 600})

	every := timerSnapshot(300, false)
	checkCadences(t, every, Cadence{Kind: "every", Seconds: 300, DerivedNextFireAt: projectionAt(300).Format(time.RFC3339Nano)})
	every.Clock.lastClockFire = projectionAt(600)
	checkCadences(t, every, Cadence{Kind: "every", Seconds: 300, DerivedNextFireAt: projectionAt(900).Format(time.RFC3339Nano)})
	checkCadences(t, Snapshot{Condition: Condition{OutputMatch: "ready"}}, Cadence{Kind: "output"})
	checkCadences(t, Snapshot{Condition: Condition{WildcardEvents: true}}, Cadence{Kind: "events"})

	progress := Snapshot{Condition: Condition{ProgressIntervalMS: 1_000}, CreatedAt: projectionAt(0), Clock: Clock{lastClockFire: projectionAt(2)}}
	checkCadences(t, progress, Cadence{Kind: "progress", Seconds: 1, DerivedNextFireAt: projectionAt(3).Format(time.RFC3339Nano)})
	// An output delivery after the last tick cannot advance that clock.
	progress.OutputMatch = "ready"
	progress.Clock.lastClockFire = projectionAt(1)
	progress.Accounting.deliveryTimes = []time.Time{projectionAt(1), projectionAt(30)}
	checkCadences(t, progress, Cadence{Kind: "output"}, Cadence{Kind: "progress", Seconds: 1, DerivedNextFireAt: projectionAt(2).Format(time.RFC3339Nano)})
}

// A send-routed one-shot can tick before delivery or durable teardown.
func TestWatchDerivedNextFireOneShotFiredPendingSettlementHasNoNextFire(t *testing.T) {
	t.Parallel()
	after := timerSnapshot(600, true)
	checkCadences(t, after, Cadence{Kind: "after", Seconds: 600, DerivedNextFireAt: projectionAt(600).Format(time.RFC3339Nano)})
	after.Clock.lastClockFire = projectionAt(600)
	checkCadences(t, after, Cadence{Kind: "after", Seconds: 600})
	every := timerSnapshot(300, false)
	every.Clock = after.Clock
	checkCadences(t, every, Cadence{Kind: "every", Seconds: 300, DerivedNextFireAt: projectionAt(900).Format(time.RFC3339Nano)})
}

func TestWatchOneShotFiredByConditionIsSpent(t *testing.T) {
	t.Parallel()
	s := timerSnapshot(600, true)
	if !s.Active() {
		t.Fatal("unfired one-shot reports spent")
	}
	checkCadences(t, s, Cadence{Kind: "after", Seconds: 600, DerivedNextFireAt: projectionAt(600).Format(time.RFC3339Nano)})
	s.Accounting = Accounting{deliveries: 1, deliveryTimes: []time.Time{projectionAt(30)}}
	if s.Active() {
		t.Fatal("one-shot fired by a condition reports armed")
	}
	checkCadences(t, s, Cadence{Kind: "after", Seconds: 600})
}

func TestWatchRepeatingNextFireNeverAdvancesFromAnOlderClockFire(t *testing.T) {
	t.Parallel()
	s := timerSnapshot(300, false)
	s.Clock.lastClockFire = projectionAt(-120)
	checkCadences(t, s, Cadence{Kind: "every", Seconds: 300, DerivedNextFireAt: projectionAt(300).Format(time.RFC3339Nano)})
}
