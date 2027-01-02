package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

type registryKey struct {
	Session string
	Target  string
}

func TestRegistryZeroValueReady(t *testing.T) {
	t.Parallel()
	var reg Registry[registryKey, string]
	if got := reg.Len(); got != 0 {
		t.Fatalf("zero Len() = %d, want 0", got)
	}
	if got := reg.Get(registryKey{Session: "s1", Target: "job_1"}); got != "" {
		t.Fatalf("zero Get(missing) = %q, want empty", got)
	}
	for value := range reg.Values() {
		t.Fatalf("zero Values() yielded %q", value)
	}
	for key, value := range reg.All() {
		t.Fatalf("zero All() yielded %v -> %q", key, value)
	}
	for value := range reg.Detached() {
		t.Fatalf("zero Detached() yielded %q", value)
	}
	if reg.IsDetached("x") {
		t.Fatal("zero registry reports a value detached")
	}
	if got := reg.LenDetached(); got != 0 {
		t.Fatalf("zero LenDetached() = %d, want 0", got)
	}
}

func TestRegistryPutGetRemoveReplace(t *testing.T) {
	t.Parallel()
	var reg Registry[registryKey, *string]
	firstKey := registryKey{Session: "s1", Target: "job_1"}
	secondKey := registryKey{Session: "s1", Target: "job_2"}
	if got := reg.Get(firstKey); got != nil {
		t.Fatalf("Get on empty registry = %v, want nil", got)
	}
	first := new(string)
	second := new(string)
	reg.Put(firstKey, first)
	reg.Put(secondKey, second)
	if got := reg.Get(firstKey); got != first {
		t.Fatalf("Get(first) = %p, want first value", got)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("Len() = %d, want 2", got)
	}
	replacement := new(string)
	reg.Put(firstKey, replacement)
	if got := reg.Get(firstKey); got != replacement {
		t.Fatalf("Get(first) after replace = %p, want replacement", got)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("Len() after replace = %d, want 2", got)
	}
	reg.Remove(firstKey)
	if got := reg.Get(firstKey); got != nil {
		t.Fatal("removed value is still registered")
	}
	if got := reg.Len(); got != 1 {
		t.Fatalf("Len() after remove = %d, want 1", got)
	}
	reg.Remove(firstKey)
	if got := reg.Len(); got != 1 {
		t.Fatalf("second Remove(first) changed Len() to %d, want 1", got)
	}
	var values []*string
	for value := range reg.Values() {
		values = append(values, value)
	}
	if len(values) != 1 || values[0] != second {
		t.Fatalf("Values() = %v, want [second]", values)
	}
	entries := maps.Collect(reg.All())
	if len(entries) != 1 || entries[secondKey] != second {
		t.Fatalf("All() = %v, want {%v: second}", entries, secondKey)
	}
}

func TestRegistryValuesAndAllFollowLiveState(t *testing.T) {
	t.Parallel()
	var reg Registry[registryKey, string]
	key := registryKey{Session: "s1", Target: "job_1"}
	reg.Put(key, "value")
	var values []string
	for value := range reg.Values() {
		values = append(values, value)
	}
	if !slices.Equal(values, []string{"value"}) {
		t.Fatalf("Values() = %v, want [value]", values)
	}
	entries := maps.Collect(reg.All())
	if len(entries) != 1 || entries[key] != "value" {
		t.Fatalf("All() = %v, want %v -> value", entries, key)
	}
	reg.Put(key, "updated")
	values = values[:0]
	for value := range reg.Values() {
		values = append(values, value)
	}
	if !slices.Equal(values, []string{"updated"}) {
		t.Fatalf("Values() after replace = %v, want [updated]", values)
	}
	entries = maps.Collect(reg.All())
	if len(entries) != 1 || entries[key] != "updated" {
		t.Fatalf("All() after replace = %v, want %v -> updated", entries, key)
	}
}

func TestRegistryDetachedSet(t *testing.T) {
	t.Parallel()
	var reg Registry[registryKey, string]
	first, second := "first", "second"
	if got := reg.LenDetached(); got != 0 {
		t.Fatalf("empty LenDetached() = %d, want 0", got)
	}
	if reg.IsDetached(first) {
		t.Fatal("empty registry reports first detached")
	}
	reg.MarkDetached(first)
	reg.MarkDetached(second)
	reg.MarkDetached(first)
	if got := reg.LenDetached(); got != 2 {
		t.Fatalf("LenDetached() = %d, want 2", got)
	}
	if !reg.IsDetached(first) || !reg.IsDetached(second) {
		t.Fatal("marked values are not detached")
	}
	detached := map[string]bool{}
	for value := range reg.Detached() {
		detached[value] = true
	}
	if len(detached) != 2 || !detached[first] || !detached[second] {
		t.Fatalf("Detached() = %v, want first and second", detached)
	}
	reg.UnmarkDetached(first)
	if reg.IsDetached(first) {
		t.Fatal("unmarked value is still detached")
	}
	if got := reg.LenDetached(); got != 1 {
		t.Fatalf("LenDetached() after unmark = %d, want 1", got)
	}
	detached = map[string]bool{}
	for value := range reg.Detached() {
		detached[value] = true
	}
	if len(detached) != 1 || !detached[second] {
		t.Fatalf("Detached() after unmark = %v, want [second]", detached)
	}
	reg.UnmarkDetached(first)
	if got := reg.LenDetached(); got != 1 {
		t.Fatalf("second UnmarkDetached() changed LenDetached() to %d, want 1", got)
	}
}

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
	for field := range strings.FieldsSeq(rosterFrameField(frame, "trigger: ")) {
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
		current := next + segment
		if merged, _ := MergeRosterFrames(body+over, current, 1); merged != current {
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
		local := batch("local:")
		merged, _ := MergeRosterFrames(local, batch("remote:"), 0)
		refs := rosterJSONForTest[[]string](t, rosterFrameField(merged, "roster_dropped_refs: "))
		recovery := rosterJSONForTest[map[string]json.RawMessage](t, rosterFrameField(merged, "roster_recovery: "))
		kept := rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(merged, "roster_events: "))
		revision, changes := rosterTriggerNumbersForTest(t, merged)
		if rosterFrameField(merged, "roster_dropped: ") != "70" || !slices.Equal(refs, want[:64]) || string(recovery["unlisted"]) != "6" || revision != 0 || changes != len(kept)+70 {
			t.Fatalf("inherited refs=%v recovery=%s trigger=%d changes=%d kept=%d", refs, recovery, revision, changes, len(kept))
		}
		checkScoped := func(frame string, visible []string, unlisted int) {
			t.Helper()
			scoped := FilterRosterFrame(frame, 7, func(refs []string, _ bool) map[string]bool {
				allowed := make(map[string]bool)
				for _, ref := range refs {
					allowed[ref] = slices.Contains(visible, ref)
				}
				return allowed
			})
			refs := rosterJSONForTest[[]string](t, rosterFrameField(scoped, "roster_dropped_refs: "))
			revision, changes := rosterTriggerNumbersForTest(t, scoped)
			recovery := rosterJSONForTest[map[string]json.RawMessage](t, rosterFrameField(scoped, "roster_recovery: "))
			if !slices.Equal(refs, visible) || revision != 7 || changes != len(visible)+unlisted || rosterFrameField(scoped, "roster_dropped: ") != strconv.Itoa(changes) || string(recovery["unlisted"]) != strconv.Itoa(unlisted) {
				t.Fatalf("scoped recovery refs=%v revision=%d changes=%d recovery=%s", refs, revision, changes, recovery)
			}
		}
		checkScoped(merged, want[:64], 6)
		checkScoped(merged, []string{want[1], want[20]}, 6)
		checkScoped(local, []string{want[1], want[20]}, 0)
		if frame := FilterRosterFrame(merged, 7, func([]string, bool) map[string]bool { return nil }); frame != "" {
			t.Fatal("revoked recovery refs triggered a roster delivery")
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
	merged, trigger := MergeRosterFrames(previous, currentBody+currentSegment, 5)
	if trigger != rosterFrameField(merged, "trigger: ") {
		t.Fatalf("merged trigger=%q frame trigger=%q", trigger, rosterFrameField(merged, "trigger: "))
	}
	revision, changes := rosterTriggerNumbersForTest(t, merged)
	rows := rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(merged, "roster_events: "))
	if revision != 5 || len(rows) != 29 || changes != len(rows) {
		t.Fatalf("distinct merge trigger revision=%d changes=%d coalesced events=%d", revision, changes, len(rows))
	}
	currentBody, currentSegment = rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 6, Events: append(batch("local", 10, 7), batch("sfo", 0, 5)...)})
	merged, _ = MergeRosterFrames(previous, currentBody+currentSegment, 6)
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
	if merged, _ := MergeRosterFrames(frame, current, 1); merged != current {
		t.Fatalf("coalescing changed the current frame: got=%q want=%q", merged, current)
	}
	malformed := body + "roster_events: [{\n"
	fromMalformed, _ := MergeRosterFrames(malformed, current, 1)
	toMalformed, _ := MergeRosterFrames(frame, malformed, 1)
	if fromMalformed != current || toMalformed != malformed {
		t.Fatal("invalid roster JSON did not fall back to the current frame")
	}
	resync, markers := rosterFrameForTest(t, appwire.SessionRosterUpdate{Initial: true, Resync: true, Events: []appwire.RosterEvent{row}})
	resyncMerged, _ := MergeRosterFrames(frame, resync+markers, 1)
	if rosterFrameField(markers, "roster_initial: ") != "true" || rosterFrameField(markers, "roster_resync: ") != "true" || rosterFrameField(markers, "roster_events: ") != "" || resyncMerged != resync+markers {
		t.Fatal("resync lost markers or retained events")
	}
	retained, retainedTrigger := MergeRosterFrames(resync+markers, current, 1)
	if rosterFrameField(retained, "roster_initial: ") != "" || rosterFrameField(retained, "roster_resync: ") != "true" || rosterFrameField(retained, "roster_events: ") != rosterFrameField(current, "roster_events: ") {
		t.Fatal("delta did not preserve resync precedence")
	}
	if retainedTrigger != rosterFrameField(retained, "trigger: ") {
		t.Fatalf("retained trigger=%q frame trigger=%q", retainedTrigger, rosterFrameField(retained, "trigger: "))
	}
	if revision, changes := rosterTriggerNumbersForTest(t, retained); revision != 1 || changes != 1 {
		t.Fatalf("retained resync trigger revision=%d changes=%d", revision, changes)
	}
	other := appwire.RosterEvent{Ref: "remote:body-token", Kind: "new"}
	row.ID, row.Kind = "replacement-token", "new"
	next, delta := rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 2, Events: []appwire.RosterEvent{other, {}, row}})
	merged, _ := MergeRosterFrames(frame, next+delta, 2)
	rows := rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(merged, "roster_events: "))
	if len(rows) != 2 || rows[0].Ref != row.Ref || rows[0].ID != row.ID || rows[0].Kind != row.Kind || rows[1].Ref != other.Ref {
		t.Fatalf("merged entries=%+v", rows)
	}
	if revision, changes := rosterTriggerNumbersForTest(t, merged); revision != 2 || changes != len(rows) {
		t.Fatalf("merged trigger revision=%d changes=%d coalesced events=%d", revision, changes, len(rows))
	}

	t.Run("body bound", func(t *testing.T) {
		previousRows := make([]appwire.RosterEvent, 5)
		for i := range previousRows {
			previousRows[i] = appwire.RosterEvent{Ref: fmt.Sprintf("local:body-%02d", i), Kind: "new"}
		}
		currentRows := make([]appwire.RosterEvent, 7)
		for i := range currentRows {
			currentRows[i] = appwire.RosterEvent{Ref: fmt.Sprintf("sfo:body-%02d", i), Kind: "new"}
		}
		previousBody, previousSegment := rosterFrameForTest(t, appwire.SessionRosterUpdate{Revision: 3, Events: previousRows})
		trigger, segment, err := RosterSegment(appwire.SessionRosterUpdate{Revision: 4, Events: currentRows})
		if err != nil {
			t.Fatal(err)
		}
		empty := Frame("watch-token", "", "hub:roster", trigger, "delivery-token", events.SessionEvent{}, nil, nil)
		// A note reaching the message bound can expand across lines to fill the
		// frame body exactly; growing the change count by a digit must not pass
		// the separate body bound.
		expanded := FrameMaxChars - utf8.RuneCountInString(empty) - len("note: ") - 1
		newlines := expanded / 3
		note := strings.Repeat("\n", newlines) + strings.Repeat("x", expanded-3*newlines)
		if utf8.RuneCountInString(note) > messageMaxChars {
			t.Fatalf("note fixture=%d runes, exceeds the message bound %d", utf8.RuneCountInString(note), messageMaxChars)
		}
		currentBody := Frame("watch-token", note, "hub:roster", trigger, "delivery-token", events.SessionEvent{}, nil, nil)
		if got := utf8.RuneCountInString(currentBody); got != FrameMaxChars {
			t.Fatalf("note fixture body=%d runes, want %d", got, FrameMaxChars)
		}
		merged, _ := MergeRosterFrames(previousBody+previousSegment, currentBody+segment, 4)
		body, _, found := strings.Cut(merged, "roster_events: ")
		if !found {
			t.Fatal("merged frame lost the roster segment")
		}
		if n := utf8.RuneCountInString(body); n > FrameMaxChars {
			t.Fatalf("merged body=%d runes, want <= %d", n, FrameMaxChars)
		}
		rows := rosterJSONForTest[[]appwire.RosterEvent](t, rosterFrameField(merged, "roster_events: "))
		if revision, changes := rosterTriggerNumbersForTest(t, merged); revision != 4 || len(rows) != 12 || changes != len(rows) {
			t.Fatalf("bounded merge trigger revision=%d changes=%d coalesced events=%d", revision, changes, len(rows))
		}
	})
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

func TestNormalizeWatchSource(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		_, err := NormalizeSource("")
		requireInvalidRequest(t, err, "source")
	})
	t.Run("whitespace only", func(t *testing.T) {
		_, err := NormalizeSource("   ")
		if err == nil {
			t.Fatalf("expected error for whitespace-only source")
		}
	})
	t.Run("self", func(t *testing.T) {
		src, err := NormalizeSource("self")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != SelfSession {
			t.Fatalf("Kind = %v", src.Kind)
		}
		if src.Public != "self" {
			t.Fatalf("Public = %q", src.Public)
		}
	})
	t.Run("parent", func(t *testing.T) {
		src, err := NormalizeSource("parent")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != ParentSession {
			t.Fatalf("Kind = %v", src.Kind)
		}
	})
	t.Run("job id", func(t *testing.T) {
		src, err := NormalizeSource("job_abc123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != ConcreteJob {
			t.Fatalf("Kind = %v", src.Kind)
		}
		if src.Public != "job_abc123" {
			t.Fatalf("Public = %q", src.Public)
		}
	})
	t.Run("job id with job: prefix", func(t *testing.T) {
		src, err := NormalizeSource("job:job_abc123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != ConcreteJob {
			t.Fatalf("Kind = %v", src.Kind)
		}
		if src.Public != "job_abc123" {
			t.Fatalf("Public = %q, want job_abc123 (prefix stripped)", src.Public)
		}
	})
	t.Run("delegate id", func(t *testing.T) {
		src, err := NormalizeSource("dlg_abc123")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if src.Kind != Delegate {
			t.Fatalf("Kind = %v", src.Kind)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		_, err := NormalizeSource("unknown_source")
		if err == nil || !strings.Contains(err.Error(), "source_not_watchable") {
			t.Fatalf("expected source_not_watchable error, got %v", err)
		}
	})
}

func TestWatchPublicSource(t *testing.T) {
	t.Parallel()
	t.Run("non-empty source", func(t *testing.T) {
		if got := PublicSource("self", "job_123"); got != "self" {
			t.Fatalf("expected 'self', got %q", got)
		}
	})
	t.Run("empty source with caller target", func(t *testing.T) {
		if got := PublicSource("", Caller); got != "self" {
			t.Fatalf("expected 'self', got %q", got)
		}
	})
	t.Run("empty source with job target", func(t *testing.T) {
		if got := PublicSource("", "job_123"); got != "job_123" {
			t.Fatalf("expected 'job_123', got %q", got)
		}
	})
}

func TestIsWatchSessionTarget(t *testing.T) {
	t.Parallel()
	if !IsSessionTarget(Caller) {
		t.Fatalf("expected true for caller alias")
	}
	if !IsSessionTarget("*") {
		t.Fatalf("expected true for '*'")
	}
	if IsSessionTarget("job_123") {
		t.Fatalf("expected false for job target")
	}
	if IsSessionTarget("dlg_123") {
		t.Fatalf("expected false for delegate target")
	}
	if IsSessionTarget("") {
		t.Fatalf("expected false for empty target")
	}
}

func TestWatchTargetNotFoundError(t *testing.T) {
	t.Parallel()
	err := TargetNotFoundError("job_123")
	if !errors.Is(err, ErrTargetNotFound) {
		t.Fatalf("expected ErrTargetNotFound, got %v", err)
	}
	if !strings.Contains(err.Error(), "job_123") {
		t.Fatalf("expected target in error: %v", err)
	}
}

func TestWatchTargetTerminalError(t *testing.T) {
	t.Parallel()
	err := TargetTerminalError("job_456", "completed")
	if !strings.Contains(err.Error(), "job_456") {
		t.Fatalf("expected target in error: %v", err)
	}
	if !strings.Contains(err.Error(), "completed") {
		t.Fatalf("expected status in error: %v", err)
	}
	if !strings.Contains(err.Error(), "target_terminal") {
		t.Fatalf("expected 'target_terminal' in error: %v", err)
	}
}

func TestStableWatchSourceID(t *testing.T) {
	t.Parallel()
	t.Run("explicit delegate ID", func(t *testing.T) {
		if id := StableSourceID(Request{SourceDelegateID: "dlg_1"}); id != "dlg_1" {
			t.Fatalf("expected 'dlg_1', got %q", id)
		}
	})
	t.Run("source is delegate", func(t *testing.T) {
		if id := StableSourceID(Request{Source: "dlg_abc"}); id != "dlg_abc" {
			t.Fatalf("expected 'dlg_abc', got %q", id)
		}
	})
	t.Run("source is job", func(t *testing.T) {
		if id := StableSourceID(Request{Source: "job_123"}); id != "" {
			t.Fatalf("expected empty for job source, got %q", id)
		}
	})
	t.Run("empty", func(t *testing.T) {
		if id := StableSourceID(Request{}); id != "" {
			t.Fatalf("expected empty for empty args, got %q", id)
		}
	})
}

func TestStableWatchSourceSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("no stable source", func(t *testing.T) {
		if snap := stableWatchSourceSnapshot(Request{}); snap != "" {
			t.Fatalf("expected empty for no stable source, got %q", snap)
		}
	})
	t.Run("with delegate source", func(t *testing.T) {
		if snap := stableWatchSourceSnapshot(Request{Source: "dlg_abc"}); snap != "dlg_abc" {
			t.Fatalf("expected 'dlg_abc', got %q", snap)
		}
	})
	t.Run("with stable receiver", func(t *testing.T) {
		if snap := stableWatchSourceSnapshot(Request{Source: "self", StableReceiver: true}); snap != "self" {
			t.Fatalf("expected 'self', got %q", snap)
		}
	})
}

func TestApplyStableReceiverWatchSend(t *testing.T) {
	t.Parallel()
	t.Run("nil args", func(t *testing.T) {
		ApplyStableReceiverSend(nil) // should be a no-op
	})
	t.Run("existing send", func(t *testing.T) {
		a := &Request{Send: &Send{To: "dlg_1"}}
		ApplyStableReceiverSend(a)
		if a.Send.To != "dlg_1" {
			t.Fatalf("expected existing send to be preserved")
		}
	})
	t.Run("stable receiver creates send", func(t *testing.T) {
		a := &Request{StableReceiver: true}
		ApplyStableReceiverSend(a)
		if a.Send == nil {
			t.Fatalf("expected send to be created")
		}
		if a.Send.To != StableReceiverTarget {
			t.Fatalf("expected To=%q, got %q", StableReceiverTarget, a.Send.To)
		}
		if !a.ReceiverSendInternal {
			t.Fatalf("expected ReceiverSendInternal=true")
		}
	})
	t.Run("non-stable no send", func(t *testing.T) {
		a := &Request{}
		ApplyStableReceiverSend(a)
		if a.Send != nil {
			t.Fatalf("expected nil send for non-stable receiver")
		}
	})
}

func TestErrWatchTargetNotFound(t *testing.T) {
	t.Parallel()
	if ErrTargetNotFound == nil {
		t.Fatalf("expected non-nil sentinel")
	}
	if ErrTargetNotFound.Error() != "target_not_found" {
		t.Fatalf("error = %q", ErrTargetNotFound.Error())
	}
}

// The config hash is the watch's identity: spellings of one request hash
// alike, and changing what is watched, what fires it, or who receives it changes
// the hash.
func TestNormalizedWatchConfigHashIdentity(t *testing.T) {
	base := func() Request {
		return Request{
			Target:             "job_config",
			OutputMatch:        "ready",
			Events:             []string{"assistant.tool", "communicate"},
			EventFilter:        &EventFilter{ToolName: "read_file", Status: "ok"},
			Send:               &Send{To: "dlg_config"},
			ReceiverSessionID:  "receiver",
			ReceiverDelegateID: "dlg_config",
		}
	}
	want := ConfigHash(base())

	same := base()
	same.Events = []string{"communicate", "assistant.tool"}
	same.ReceiverSessionID = " receiver "
	same.ReceiverDelegateID = " dlg_config "
	if got := ConfigHash(same); got != want {
		t.Fatalf("equivalent request hashed differently: %q vs %q", got, want)
	}

	for name, edit := range map[string]func(*Request){
		"receiver session":  func(a *Request) { a.ReceiverSessionID = "other" },
		"receiver delegate": func(a *Request) { a.ReceiverDelegateID = "dlg_other" },
		"events":            func(a *Request) { a.Events = []string{"communicate"} },
		"target":            func(a *Request) { a.Target = "job_other" },
		"output match":      func(a *Request) { a.OutputMatch = "done" },
		"every":             func(a *Request) { a.Every = 3 },
		"filter tool":       func(a *Request) { a.EventFilter.ToolName = "shell" },
		"filter status":     func(a *Request) { a.EventFilter.Status = "error" },
		"send target":       func(a *Request) { a.Send.To = "dlg_other" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := base()
			edit(&changed)
			if ConfigHash(changed) == want {
				t.Fatalf("changing %s left the hash unchanged", name)
			}
		})
	}
}

// TestNormalizedWatchConfigHash_TimerModeAndNoteAreIdentity pins what a timer's
// configured identity is. A one-shot and a repeating timer collapse to the same
// derived interval, and the note is what the fire says when it arrives, so a
// hash built from the derived interval alone calls three different watches the
// same watch.
func TestNormalizedWatchConfigHash_TimerModeAndNoteAreIdentity(t *testing.T) {
	t.Parallel()
	base := Request{Operation: "create", Source: "self", Target: "caller"}
	timer := func(mutate func(*Request)) Request {
		a := base
		mutate(&a)
		return a
	}
	hashes := map[string]string{}
	for _, tc := range []struct {
		name string
		args Request
	}{
		{"after_300", timer(func(a *Request) { a.AfterSeconds = 300 })},
		{"repeat_300", timer(func(a *Request) { a.RepeatSeconds = 300 })},
		{"repeat_300_note", timer(func(a *Request) { a.RepeatSeconds = 300; a.Note = "check the build" })},
		{"repeat_300_other_note", timer(func(a *Request) { a.RepeatSeconds = 300; a.Note = "check the deploy" })},
	} {
		hash := ConfigHash(tc.args)
		if previous, clash := hashes[hash]; clash {
			t.Errorf("%s hashes the same as %s (%s); timer mode and note are part of the identity", tc.name, previous, hash)
			continue
		}
		hashes[hash] = tc.name
	}
}
