package admission

import (
	"encoding/json"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
)

// testImage stands in for the agent's image attachment: the inbox only
// counts and carries images.
type testImage struct {
	MediaType string
}

func testSteering(text, clientMutationID string) Steering[testImage] {
	return Steering[testImage]{Text: text, ClientMutationID: clientMutationID}
}

func steeringTexts(entries []Steering[testImage]) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Text)
	}
	return out
}

func TestS2Cov_QueuedEntryPreviewLine(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		entry Input[testImage]
		want  string
	}{
		{"text wins", Input[testImage]{Text: "hello\nworld"}, "hello"},
		{"single image", Input[testImage]{Images: []testImage{{}}}, "[image]"},
		{"multiple images", Input[testImage]{Images: []testImage{{}, {}, {}}}, "[3 images]"},
		{"empty", Input[testImage]{}, ""},
		{"blank text falls to image", Input[testImage]{Text: "   ", Images: []testImage{{}}}, "[image]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.entry.PreviewLine(); got != tc.want {
				t.Fatalf("queuedEntryPreviewLine = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPopSteeringMarksClientSteerInFlight(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.AppendSteering(testSteering("daemon", ""))
	in.AppendSteering(testSteering("client", "cm-1"))

	first, ok := in.PopSteering(Holds{})
	if !ok || first.Text != "daemon" {
		t.Fatalf("first pop = %q, %v; want daemon", first.Text, ok)
	}
	if _, inFlight := in.InFlightState("cm-1"); inFlight {
		t.Fatal("daemon steer pop marked a client steer in flight")
	}

	second, ok := in.PopSteering(Holds{})
	if !ok || second.Text != "client" {
		t.Fatalf("second pop = %q, %v; want client", second.Text, ok)
	}
	state, inFlight := in.InFlightState("cm-1")
	if !inFlight || state != "" {
		t.Fatalf("popped client steer state = %q, %v; want in flight with an empty state", state, inFlight)
	}
	if _, ok := in.PopSteering(Holds{}); ok {
		t.Fatal("queue still had an entry after both steers were popped")
	}

	in.SteeringLanded("cm-1")
	if _, inFlight := in.InFlightState("cm-1"); inFlight {
		t.Fatal("landed steer is still in flight")
	}
	if len(in.InFlightSnapshot()) != 0 {
		t.Fatalf("in-flight snapshot after landing = %v; want empty", in.InFlightSnapshot())
	}
}

func TestRecordedSteeringAwaitingMarkReportsOnlyRecordedSteers(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.AppendSteering(testSteering("a", "cm-a"))
	in.AppendSteering(testSteering("b", "cm-b"))
	for range 2 {
		if _, ok := in.PopSteering(Holds{}); !ok {
			t.Fatal("pop refused a queued steer")
		}
	}
	in.MarkSteeringRecorded("cm-a", "incorporated")

	ids, states := in.RecordedSteeringAwaitingMark()
	if !slices.Equal(ids, []string{"cm-a"}) || states["cm-a"] != "incorporated" || len(states) != 1 {
		t.Fatalf("recorded awaiting mark = %v %v; want only cm-a incorporated", ids, states)
	}

	in.SteeringLanded("cm-a")
	if ids, _ := in.RecordedSteeringAwaitingMark(); len(ids) != 0 {
		t.Fatalf("recorded awaiting mark after landing = %v; want none", ids)
	}
	if _, inFlight := in.InFlightState("cm-b"); !inFlight {
		t.Fatal("landing cm-a ended cm-b's in-flight window")
	}
}

func TestReflectClientSteeringKeepsDaemonEntriesAndSkipsInFlight(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.AppendSteering(testSteering("popped", "cm-popped"))
	in.AppendSteering(testSteering("daemon", ""))
	if popped, ok := in.PopSteering(Holds{}); !ok || popped.Text != "popped" {
		t.Fatalf("pop = %q, %v; want popped", popped.Text, ok)
	}

	// The store still holds the popped steer as accepted until its
	// incorporation lands, and it accepted cm-new after that pop.
	in.ReflectClientSteering([]Steering[testImage]{testSteering("popped", "cm-popped"), testSteering("new", "cm-new")})

	got := steeringTexts(in.SteeringSnapshot())
	if !slices.Equal(got, []string{"daemon", "new"}) {
		t.Fatalf("reflected queue = %v; want daemon then new", got)
	}
}

func TestRemoveTurnOwnedSteeringRemovesOnlyThatTurnsEntries(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	visionTurn := NewTurnOwner()
	in.AppendSteering(testSteering("daemon", ""))
	in.AppendTurnOwnedSteering(testSteering("vision-a", ""), visionTurn)
	in.AppendTurnOwnedSteering(testSteering("vision-b", ""), visionTurn)
	in.AppendSteering(testSteering("user", "cm-user"))

	if !in.RemoveTurnOwnedSteering() {
		t.Fatal("remove reported no owners to remove")
	}
	if got := steeringTexts(in.SteeringSnapshot()); !slices.Equal(got, []string{"daemon", "user"}) {
		t.Fatalf("queue after removing the turn's steering = %v; want daemon, user", got)
	}
	if in.RemoveTurnOwnedSteering() {
		t.Fatal("remove reported owners a second time")
	}
}

func TestClearTurnOwnedSteeringForgetsOwnersWithoutTouchingTheQueue(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.AppendTurnOwnedSteering(testSteering("vision", ""), NewTurnOwner())
	in.ClearTurnOwnedSteering()
	if in.RemoveTurnOwnedSteering() {
		t.Fatal("cleared owners still removed steering")
	}
	if got := steeringTexts(in.SteeringSnapshot()); !slices.Equal(got, []string{"vision"}) {
		t.Fatalf("queue after clearing owners = %v; want vision", got)
	}
}

func TestReplaceSteeringRestoresEntryIdentity(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.AppendTurnOwnedSteering(testSteering("vision", ""), NewTurnOwner())
	restored := []Steering[testImage]{{
		Text: "restored", Kind: events.SteeringKindTaskList,
		ClientMutationID: "cm-1", StableTurnID: "turn-1",
		Provenance: &provenance.Causal{}, Images: []testImage{{MediaType: "image/png"}},
	}}

	in.AppendSteering(testSteering("live", ""))
	in.ReplaceSteering(restored)

	queued := in.SteeringSnapshot()
	if len(queued) != 1 || queued[0].ClientMutationID != "cm-1" || queued[0].StableTurnID != "turn-1" ||
		queued[0].Kind != events.SteeringKindTaskList || queued[0].Provenance == nil ||
		len(queued[0].Images) != 1 {
		t.Fatalf("restored entry lost identity: %+v", queued[0])
	}
}

func TestSteeringJSONKeepsItsWireFields(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(Steering[testImage]{
		Text: "t", Images: []testImage{{MediaType: "image/png"}}, Files: []schema.AttachedFile{{Path: "p"}},
		SkillNames: []string{"s"}, CommandNames: []string{"c"},
		ClientMutationID: "cm", StableTurnID: "st", Source: events.SteeringSourceUser, Kind: "kind",
	})
	if err != nil {
		t.Fatalf("marshal steering: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("decode steering: %v", err)
	}
	for _, key := range []string{"text", "images", "files", "skill_names", "command_names", "client_mutation_id", "stable_turn_id", "source", "kind"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("marshaled steering lacks %q: %s", key, data)
		}
	}
	if _, ok := fields["turnOwner"]; ok {
		t.Fatalf("marshaled steering exposes the turn owner: %s", data)
	}
}

func TestInputJSONKeepsItsWireFieldsAndHidesTheCarrier(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(Input[testImage]{
		ID: "q_1", Text: "t", Images: []testImage{{}}, SteeringCarrier: true, ClientMutationID: "cm",
	})
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("decode input: %v", err)
	}
	if string(fields["id"]) != `"q_1"` {
		t.Fatalf("id field = %s; want q_1", fields["id"])
	}
	if _, ok := fields["client_mutation_id"]; !ok {
		t.Fatalf("marshaled input lacks client_mutation_id: %s", data)
	}
	if _, ok := fields["SteeringCarrier"]; ok {
		t.Fatalf("marshaled input exposes the carrier flag: %s", data)
	}
}

func TestHoldsKeepLeavesDaemonSteeringAndHumanNotesUnheld(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		holds Holds
		msg   Steering[testImage]
		held  bool
	}{
		{"zero holds release everything", Holds{}, testSteering("user", "cm"), false},
		{"sent holds a sent user steer", Holds{sent: true}, testSteering("user", "cm"), true},
		{"sent holds a sent steer without a mutation", Holds{sent: true}, Steering[testImage]{Text: "user", Source: events.SteeringSourceUser}, false},
		{"sent never holds a human note", Holds{sent: true}, Steering[testImage]{Text: "note", ClientMutationID: "cm", Kind: events.SteeringKindHumanNote}, false},
		{"sent never holds daemon steering", Holds{sent: true}, testSteering("daemon", ""), false},
		{"peers hold a peer message", Holds{peers: true}, Steering[testImage]{Text: "peer", Source: events.SteeringSourcePeer}, true},
		{"peers off releases a peer message", Holds{sent: true}, Steering[testImage]{Text: "peer", Source: events.SteeringSourcePeer}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.holds.Keep(tc.msg); got != tc.held {
				t.Fatalf("Keep = %v; want %v", got, tc.held)
			}
		})
	}
}

func TestPopSteeringSkipsHeldEntriesInOrder(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.AppendSteering(testSteering("user-a", "cm-a"))
	in.AppendSteering(Steering[testImage]{Text: "peer", Source: events.SteeringSourcePeer})
	in.AppendSteering(testSteering("user-b", "cm-b"))

	entry, ok := in.PopSteering(Holds{peers: true})
	if !ok || entry.Text != "user-a" {
		t.Fatalf("pop under peer hold = %q, %v; want user-a", entry.Text, ok)
	}
	// The peer message is released once only sent steers are held.
	entry, ok = in.PopSteering(Holds{sent: true})
	if !ok || entry.Text != "peer" {
		t.Fatalf("pop under the sent hold = %q, %v; want peer", entry.Text, ok)
	}
	if _, ok := in.PopSteering(Holds{sent: true, peers: true}); ok {
		t.Fatal("a held entry was popped")
	}
	if got := steeringTexts(in.SteeringSnapshot()); !slices.Equal(got, []string{"user-b"}) {
		t.Fatalf("queue after held pops = %v; want user-b", got)
	}
}

func TestDrainSteeringMarksArrivalsDrainedAndKeepsNothing(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	if drained := in.DrainSteering(); drained != nil {
		t.Fatalf("empty drain = %v; want nil", drained)
	}
	in.AppendSteering(testSteering("a", "cm-a"))
	in.NoteSteerArrival()
	if !in.SteerArrivedSinceDrain() {
		t.Fatal("arrival after no drain was not reported")
	}
	drained := in.DrainSteering()
	if !slices.Equal(steeringTexts(drained), []string{"a"}) {
		t.Fatalf("drained = %v; want a", drained)
	}
	if in.SteerArrivedSinceDrain() {
		t.Fatal("steer accepted before the drain reported as arrived after it")
	}
	if len(in.steeringQueue) != 0 {
		t.Fatal("drain left steering queued")
	}
	in.NoteSteerArrival()
	if !in.SteerArrivedSinceDrain() {
		t.Fatal("steer accepted after the drain was not reported")
	}
}

func TestDaemonSteeringPrefixStopsAtTheFirstClientSteer(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.AppendSteering(testSteering("daemon-1", ""))
	in.AppendSteering(testSteering("client", "cm-1"))
	in.AppendSteering(testSteering("daemon-2", ""))

	prefix := in.DaemonSteeringPrefix()
	if !slices.Equal(steeringTexts(prefix), []string{"daemon-1"}) {
		t.Fatalf("daemon prefix = %v; want daemon-1", prefix)
	}
	prefix[0].Text = "mutated"
	if got := steeringTexts(in.DaemonSteeringPrefix()); !slices.Equal(got, []string{"daemon-1"}) {
		t.Fatalf("daemon prefix shares entries with the queue: %v", got)
	}
}

func TestDaemonSourcedDropsUserPeerAndHookContextSteering(t *testing.T) {
	t.Parallel()
	queue := []Steering[testImage]{
		{Text: "daemon", Kind: events.SteeringKindImageDescription},
		{Text: "user", Source: events.SteeringSourceUser},
		{Text: "peer", Source: events.SteeringSourcePeer},
		{Text: "hook", Kind: events.SteeringKindHookContext},
	}
	if got := steeringTexts(DaemonSourced[testImage](queue)); !slices.Equal(got, []string{"daemon"}) {
		t.Fatalf("daemon-sourced = %v; want daemon", got)
	}
	if got := DaemonSourced[testImage](nil); got != nil {
		t.Fatalf("daemon-sourced of empty = %v; want nil", got)
	}
}

func TestSteeringParkedNowNeedsPendingUserSteering(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.ParkSteering()
	in.AppendSteering(testSteering("daemon", ""))
	if in.SteeringParkedNow(true) {
		t.Fatal("parked reported with only daemon steering queued")
	}
	in.AppendSteering(Steering[testImage]{Text: "peer", Source: events.SteeringSourcePeer})
	if !in.SteeringParkedNow(false) {
		t.Fatal("parked did not report a peer steer while no ask is pending")
	}
	if in.SteeringParkedNow(true) {
		t.Fatal("parked reported a peer steer while an ask is pending")
	}
	in.AppendSteering(Steering[testImage]{Text: "user", ClientMutationID: "cm-user", Source: events.SteeringSourceUser})
	if !in.SteeringParkedNow(true) {
		t.Fatal("parked did not report a user steer")
	}
	in.UnparkSteering()
	if in.SteeringParkedNow(true) {
		t.Fatal("unparked steering still reported as parked")
	}
}

func TestReflectClientInputReplacesTheQueueAndKeepsIDs(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.PrependInput(Input[testImage]{ID: "stale", Text: "stale"})
	projected := []Input[testImage]{{ID: "q-1", Text: "one"}, {ID: "q-2", Text: "two"}}
	in.ReflectClientInput(projected)

	if ids := in.QueueChangedData().IDs; !slices.Equal(ids, []string{"q-1", "q-2"}) {
		t.Fatalf("projected ids = %v; want q-1, q-2", ids)
	}
	if len(in.inputQueue) != 2 || in.inputQueue[1].Text != "two" {
		t.Fatalf("projected input queue = %+v; want q-1 then q-2", in.inputQueue)
	}
	in.PrependInput(Input[testImage]{ID: "head"})
	if in.QueueChangedData().IDs[0] != "head" {
		t.Fatal("prepend did not put the entry at the head")
	}
}

func TestQueueChangedDataOmitsCountsForAFilelessQueue(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	data := in.QueueChangedData()
	if data.Depth != 0 || data.FileCounts != nil || data.Preview != nil {
		t.Fatalf("empty queue data = %+v; want depth 0 with no slices", data)
	}
	in.ReflectClientInput([]Input[testImage]{
		{ID: "text", Text: "line one\nline two"},
		{ID: "files", Files: []schema.AttachedFile{{Path: "p"}, {Path: "q"}}},
	})
	data = in.QueueChangedData()
	if data.Depth != 2 || !slices.Equal(data.Preview, []string{"line one", "[2 files]"}) {
		t.Fatalf("queue data previews = %v", data.Preview)
	}
	if !slices.Equal(data.FileCounts, []int{0, 2}) {
		t.Fatalf("file counts = %v; want 0, 2", data.FileCounts)
	}
	in.ReflectClientInput([]Input[testImage]{{ID: "images", Images: []testImage{{}}}})
	if data := in.QueueChangedData(); data.FileCounts != nil || data.Preview[0] != "[image]" {
		t.Fatalf("image-only queue data = %+v; want no file counts", data)
	}
}

func TestPendingSchemaKeysYieldsNewestFirst(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	var seen [][]string
	for keys := range in.PendingSchemaKeys() {
		seen = append(seen, keys)
	}
	if seen != nil {
		t.Fatalf("empty queue yielded %v", seen)
	}
	in.AppendSteering(Steering[testImage]{SchemaDisclosureKeys: []string{"a"}})
	in.AppendSteering(Steering[testImage]{})
	in.AppendSteering(Steering[testImage]{SchemaDisclosureKeys: []string{"c1", "c2"}})
	for keys := range in.PendingSchemaKeys() {
		seen = append(seen, keys)
		if len(seen) == 2 {
			break
		}
	}
	if len(seen) != 2 || !slices.Equal(seen[0], []string{"c1", "c2"}) || len(seen[1]) != 0 {
		t.Fatalf("pending schema keys = %v; want c1,c2 then the empty entry, stopping early", seen)
	}
}

func TestHasQueuedReportsInputsAndSteering(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	in.AppendSteering(testSteering("daemon", ""))
	in.PrependInput(Input[testImage]{ID: "q-1"})
	if !in.HasQueued() {
		t.Fatal("queued steering and input not reported")
	}
	in.DrainSteering()
	if !in.HasQueued() {
		t.Fatal("queued input not reported")
	}
	in.ReflectClientInput(nil)
	if in.HasQueued() {
		t.Fatal("empty inbox reported as queued")
	}
}

func TestTurnOwnersTrackTurnOwnedSteering(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	if len(in.visionTurnOwners) != 0 {
		t.Fatal("a fresh inbox reported turn owners")
	}
	owner := NewTurnOwner()
	in.AppendTurnOwnedSteering(testSteering("vision", ""), owner)
	in.AppendTurnOwnedSteering(testSteering("vision-2", ""), owner)
	if got := len(in.visionTurnOwners); got != 2 {
		t.Fatalf("turn owner count = %d; want 2", got)
	}
	in.ClearTurnOwnedSteering()
	if got := len(in.visionTurnOwners); got != 0 {
		t.Fatalf("turn owner count after clearing = %d; want 0", got)
	}
}

func TestHasSteeringKindReportsAQueuedKind(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	if in.HasSteeringKind(events.SteeringKindTaskList) {
		t.Fatal("an empty queue reported a queued kind")
	}
	in.AppendSteering(Steering[testImage]{Kind: events.SteeringKindNotification})
	if in.HasSteeringKind(events.SteeringKindTaskList) {
		t.Fatal("a notification steer was reported as a task list")
	}
	in.AppendSteering(Steering[testImage]{Kind: events.SteeringKindTaskList, ClientMutationID: "cm-1"})
	if !in.HasSteeringKind(events.SteeringKindTaskList) {
		t.Fatal("a queued task list steer was not reported")
	}
}

func TestDaemonSourcedSteeringProjectsTheQueueWithoutChangingIt(t *testing.T) {
	t.Parallel()
	var in Inbox[testImage]
	if got := in.DaemonSourcedSteering(); got != nil {
		t.Fatalf("empty inbox projected %v; want nil", got)
	}
	in.AppendSteering(Steering[testImage]{Text: "daemon", Kind: events.SteeringKindImageDescription})
	in.AppendSteering(Steering[testImage]{Text: "user", Source: events.SteeringSourceUser})
	in.AppendSteering(Steering[testImage]{Text: "peer", Source: events.SteeringSourcePeer})
	in.AppendSteering(Steering[testImage]{Text: "hook", Kind: events.SteeringKindHookContext})

	if got := steeringTexts(in.DaemonSourcedSteering()); !slices.Equal(got, []string{"daemon"}) {
		t.Fatalf("daemon-sourced steering = %v; want daemon", got)
	}
	if got := steeringTexts(in.SteeringSnapshot()); !slices.Equal(got, []string{"daemon", "user", "peer", "hook"}) {
		t.Fatalf("queue after projecting = %v", got)
	}
}
