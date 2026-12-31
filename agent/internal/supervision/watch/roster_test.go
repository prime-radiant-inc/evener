package watch

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

func rosterFrameForTest(t *testing.T, update appwire.SessionRosterUpdate) (body, segment string) {
	t.Helper()
	trigger, segment, err := RosterSegment(update)
	if err != nil {
		t.Fatal(err)
	}
	return Frame("watch-token", "", "hub:roster", trigger, "delivery-token", events.SessionEvent{}, nil, nil), segment
}

func rosterJSONForTest[T any](t *testing.T, value string) T {
	t.Helper()
	var got T
	if err := json.Unmarshal([]byte(value), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func rosterTriggerNumbersForTest(t *testing.T, frame string) (revision, changes int) {
	t.Helper()
	var numbers []int
	for _, field := range strings.Fields(rosterFrameField(frame, "trigger: ")) {
		if number, err := strconv.Atoi(strings.Trim(field, ",:")); err == nil {
			numbers = append(numbers, number)
		}
	}
	if len(numbers) != 2 {
		t.Fatalf("trigger %q exposed %d numbers, want revision and change count", rosterFrameField(frame, "trigger: "), len(numbers))
	}
	return numbers[0], numbers[1]
}

func TestHubRosterSegmentWholeEntryBoundary(t *testing.T) {
	t.Parallel()
	const budget = 57344
	frameFor := func(title string) (string, string) {
		row := appwire.RosterEvent{Ref: "local:boundary", Title: title, Level: "needs_you", Kind: "needs_you"}
		return rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 1, Initial: true, Events: []appwire.RosterEvent{row}})
	}
	// Measure fixed envelope overhead independently of the budget algorithm.
	_, empty := frameFor("")
	padding := budget - utf8.RuneCountInString(empty)
	for _, char := range []string{"x", "é"} {
		title := strings.Repeat(char, padding)
		_, exact := frameFor(title)
		rows := rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(exact, "roster_events: "))
		if len(rows) != 1 || rows[0].Title != title || utf8.RuneCountInString(exact) != budget || rosterFrameField(exact, "roster_dropped: ") != "" {
			t.Fatal("the exact-boundary entry did not fit intact")
		}
		body, over := frameFor(title + char)
		rows = rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(over, "roster_events: "))
		refs := rosterJSONForTest[[]string](t, rosterFrameField(over, "roster_dropped_refs: "))
		if len(rows) != 0 || rosterFrameField(over, "roster_dropped: ") != "1" || !slices.Equal(refs, []string{"local:boundary"}) {
			t.Fatal("one-rune overflow was not a whole-entry drop")
		}
		recovery := rosterJSONForTest[map[string]json.RawMessage](t, rosterFrameField(over, "roster_recovery: "))
		tools := rosterJSONForTest[[]string](t, string(recovery["perRef"]))
		if !slices.Equal(tools, []string{"job_status", "read_transcript"}) || rosterJSONForTest[string](t, string(recovery["smallFleet"])) != "job_list" || string(recovery["unlisted"]) != "0" {
			t.Fatalf("recovery ladder=%s", recovery)
		}
		next, segment := frameFor("replacement-token")
		if current := next + segment; MergeRosterFrames(body+over, current) != current {
			t.Fatal("authoritative initial retained predecessor entries or dropped markers")
		}
	}

	t.Run("oversized ref", func(t *testing.T) {
		row := appwire.RosterEvent{Ref: strings.Repeat("x", budget)}
		_, segment := rosterFrameForTest(t, appwire.SessionRosterUpdate{Events: []appwire.RosterEvent{row}})
		fields := rosterJSONForTest[map[string]json.RawMessage](t, rosterFrameField(segment, "roster_recovery: "))
		if utf8.RuneCountInString(segment) > budget || rosterFrameField(segment, "roster_dropped_refs: ") != "[]" || string(fields["unlisted"]) != "1" {
			t.Fatal("oversized ref did not become an unlisted drop")
		}
	})

	t.Run("inherited refs", func(t *testing.T) {
		var want []string
		batch := func(prefix string) string {
			rows := make([]appwire.RosterEvent, 35)
			for i := range rows {
				rows[i].Ref = prefix + strconv.Itoa(i)
				want = append(want, rows[i].Ref)
			}
			rows[0].Title = strings.Repeat("x", budget)
			body, segment := rosterFrameForTest(t, appwire.SessionRosterUpdate{Events: rows})
			return body + segment
		}
		merged := MergeRosterFrames(batch("local:"), batch("remote:"))
		refs := rosterJSONForTest[[]string](t, rosterFrameField(merged, "roster_dropped_refs: "))
		recovery := rosterJSONForTest[map[string]json.RawMessage](t, rosterFrameField(merged, "roster_recovery: "))
		kept := rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(merged, "roster_events: "))
		revision, changes := rosterTriggerNumbersForTest(t, merged)
		if rosterFrameField(merged, "roster_dropped: ") != "70" || !slices.Equal(refs, want[:64]) || string(recovery["unlisted"]) != "6" || revision != 0 || changes != len(kept)+70 {
			t.Fatalf("inherited refs=%v recovery=%s trigger=%d changes=%d kept=%d", refs, recovery, revision, changes, len(kept))
		}
	})
}

func TestHubRosterMergeCountsCoalescedChanges(t *testing.T) {
	t.Parallel()
	batch := func(prefix string, start, count int) []appwire.RosterEvent {
		rows := make([]appwire.RosterEvent, count)
		for i := range rows {
			rows[i] = appwire.RosterEvent{Ref: fmt.Sprintf("%s:%02d", prefix, start+i), Level: "needs_you", Kind: "new"}
		}
		return rows
	}
	previousBody, previousSegment := rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 4, Events: batch("local", 0, 17)})
	previous := previousBody + previousSegment
	currentBody, currentSegment := rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 5, Events: batch("sfo", 0, 12)})
	merged := MergeRosterFrames(previous, currentBody+currentSegment)
	revision, changes := rosterTriggerNumbersForTest(t, merged)
	rows := rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(merged, "roster_events: "))
	if revision != 5 || len(rows) != 29 || changes != len(rows) {
		t.Fatalf("distinct merge trigger revision=%d changes=%d coalesced events=%d", revision, changes, len(rows))
	}
	currentBody, currentSegment = rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 6, Events: append(batch("local", 10, 7), batch("sfo", 0, 5)...)})
	merged = MergeRosterFrames(previous, currentBody+currentSegment)
	revision, changes = rosterTriggerNumbersForTest(t, merged)
	rows = rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(merged, "roster_events: "))
	if revision != 6 || len(rows) != 22 || changes != len(rows) {
		t.Fatalf("overlapping merge trigger revision=%d changes=%d coalesced events=%d", revision, changes, len(rows))
	}
}

func TestHubRosterMergePreservesCurrentBody(t *testing.T) {
	t.Parallel()
	row := appwire.RosterEvent{Ref: "local:body-token", Level: "idle", Kind: "idle"}
	body, segment := rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 1, Events: []appwire.RosterEvent{row}})
	frame := body + segment
	current := "message-token\n\n" + frame
	if merged := MergeRosterFrames(frame, current); merged != current {
		t.Fatalf("coalescing changed the current frame: got=%q want=%q", merged, current)
	}
	malformed := body + "roster_events: [{\n"
	if MergeRosterFrames(malformed, current) != current || MergeRosterFrames(frame, malformed) != malformed {
		t.Fatal("invalid roster JSON did not fall back to the current frame")
	}
	resync, markers := rosterFrameForTest(t, appwire.SessionRosterUpdate{Initial: true, Resync: true, Events: []appwire.RosterEvent{row}})
	if rosterFrameField(markers, "roster_initial: ") != "true" || rosterFrameField(markers, "roster_resync: ") != "true" || rosterFrameField(markers, "roster_events: ") != "" || MergeRosterFrames(frame, resync+markers) != resync+markers {
		t.Fatal("resync lost markers or retained events")
	}
	retained := MergeRosterFrames(resync+markers, current)
	if rosterFrameField(retained, "roster_initial: ") != "" || rosterFrameField(retained, "roster_resync: ") != "true" || rosterFrameField(retained, "roster_events: ") != rosterFrameField(current, "roster_events: ") {
		t.Fatal("delta did not preserve resync precedence")
	}
	if revision, changes := rosterTriggerNumbersForTest(t, retained); revision != 1 || changes != 1 {
		t.Fatalf("retained resync trigger revision=%d changes=%d", revision, changes)
	}
	other := appwire.RosterEvent{Ref: "remote:body-token", Kind: "new"}
	row.ID, row.Kind = "replacement-token", "new"
	next, delta := rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 2, Events: []appwire.RosterEvent{other, {}, row}})
	merged := MergeRosterFrames(frame, next+delta)
	rows := rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(merged, "roster_events: "))
	if len(rows) != 2 || rows[0].Ref != row.Ref || rows[0].ID != row.ID || rows[0].Kind != row.Kind || rows[1].Ref != other.Ref {
		t.Fatalf("merged entries=%+v", rows)
	}
	if revision, changes := rosterTriggerNumbersForTest(t, merged); revision != 2 || changes != len(rows) {
		t.Fatalf("merged trigger revision=%d changes=%d coalesced events=%d", revision, changes, len(rows))
	}
}

func TestHubRosterQuestionListUsesCompositeCountAndCapability(t *testing.T) {
	t.Parallel()
	rows := []appwire.RosterEvent{
		{Ref: "local:many-questions", Level: "needs_you", AskPending: true, PendingQuestion: &appwire.PendingQuestion{Question: "q-token", Count: 30}, CompositeList: []appwire.PendingAskCall{{TurnID: "turn-token", CallID: "call-token"}}, CompositeTotal: 1, Kind: "needs_you"},
		{Ref: "remote:old-daemon", Level: "needs_you", AskPending: true, CompositeList: []appwire.PendingAskCall{{TurnID: "other-turn", CallID: "other-call"}}, CompositeTotal: 11, Kind: "needs_you"},
		{Ref: "local:flags-only", Level: "needs_you", AskPending: true, Kind: "needs_you"},
	}
	_, segment := rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 1, Events: rows})
	got := rosterJSONForTest[[]map[string]json.RawMessage](t, rosterFrameField(segment, "roster_events: "))
	if len(got) != 3 {
		t.Fatalf("roster rows=%d, want 3", len(got))
	}
	question := rosterJSONForTest[appwire.PendingQuestion](t, string(got[0]["pendingQuestion"]))
	if question.Count != 30 || got[0]["truncatedList"] != nil || got[0]["listReason"] != nil || string(got[1]["truncatedList"]) != "true" || rosterJSONForTest[string](t, string(got[1]["listReason"])) != "unavailable" || string(got[2]["askPending"]) != "true" || got[2]["pendingQuestion"] != nil {
		t.Fatalf("per-lane list facts=%s", got)
	}
}
