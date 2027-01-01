package admission

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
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
	if data.Depth != 2 || len(data.Preview) != 2 || data.Preview[0] != "line one" || data.Preview[1] == "" {
		t.Fatalf("queue data previews = %v", data.Preview)
	}
	if !slices.Equal(data.FileCounts, []int{0, 2}) {
		t.Fatalf("file counts = %v; want 0, 2", data.FileCounts)
	}
	in.ReflectClientInput([]Input[testImage]{{ID: "images", Images: []testImage{{}}}})
	image := in.QueueChangedData()
	if image.FileCounts != nil || !slices.Equal(image.ImageCounts, []int{1}) ||
		len(image.Preview) != 1 || image.Preview[0] == "" || image.Preview[0] == data.Preview[1] {
		t.Fatalf("image-only queue data = %+v; file queue = %+v", image, data)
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

func TestQueueProjectionSeparatesFIFOFromPendingExecutions(t *testing.T) {
	t.Parallel()
	manager := schema.SessionActor{Kind: "manager"}
	snapshot := mutationstore.Snapshot{
		QueueRevision: 5,
		InputQueue: []mutationstore.QueueEntry{
			{ID: "q1", ClientMutationID: "z", Actor: manager, Input: []appwire.InputItem{
				{Type: "text", Text: "x", Mentions: []appwire.InputMention{{Offset: 0}}},
			}},
			{ID: "q2", ClientMutationID: "a"},
		},
		Journal: map[string]mutationstore.Record{
			"z": {Method: mutationstore.MethodQueue, Actor: manager},
		},
		PendingExecutions: map[string]appwire.PendingMutation{
			"a":       {ClientMutationID: "a", Method: mutationstore.MethodQueue, QueueEntryIDs: []string{"q2"}, TurnID: "turn-a", Input: []appwire.InputItem{{Type: "image", Data: []byte{1}}}},
			"done":    {ClientMutationID: "done", Method: mutationstore.MethodStart, ExecutionState: "incorporated"},
			"message": {ClientMutationID: "message", Method: mutationstore.MethodSessionMessage},
		},
	}
	queue, pending := QueueProjection(snapshot)
	if queue.Revision != 5 || !slices.Equal(queue.IDs, []string{"q1", "q2"}) || !slices.Equal(queue.ClientMutationIDs, []string{"z", "a"}) {
		t.Fatalf("queue = %+v", queue)
	}
	if len(queue.Actors) != 2 || queue.Actors[0].Kind != "manager" || queue.Actors[1].Kind != "human" {
		t.Fatalf("queue actors = %+v", queue.Actors)
	}
	if len(pending) != 2 || pending[0].ClientMutationID != "a" || pending[0].TurnID != "turn-a" || pending[1].ClientMutationID != "z" || pending[1].Actor.Kind != "manager" {
		t.Fatalf("pending = %+v", pending)
	}
	queue.Mentions[0][0].Offset = 1
	pending[0].QueueEntryIDs[0] = "other"
	pending[0].Input[0].Data[0] = 2
	pending[1].Input[0].Mentions[0].Offset = 2
	if p := snapshot.PendingExecutions["a"]; p.QueueEntryIDs[0] != "q2" || p.Input[0].Data[0] != 1 {
		t.Fatalf("projected pending execution mutated snapshot: %+v", p)
	}
	if snapshot.InputQueue[0].Input[0].Mentions[0].Offset != 0 || queue.Mentions[0][0].Offset != 1 {
		t.Fatal("queue, pending input and stored mentions share editing state")
	}
}

func TestReconcileTranscriptMatchesClaimedQueueTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		turn    string
		wantIDs []string
	}{
		{"stale", []string{"q1", "q2"}},
		{"current", []string{"q2"}},
	} {
		t.Run(tc.turn, func(t *testing.T) {
			snapshot := mutationstore.Snapshot{
				QueueRevision: 5,
				InputQueue:    []mutationstore.QueueEntry{{ID: "q1", ClientMutationID: "first"}, {ID: "q2", ClientMutationID: "next"}},
				Journal: map[string]mutationstore.Record{
					"first": {ClientMutationID: "first", Method: mutationstore.MethodQueue, StableTurnID: "current"},
				},
				PendingExecutions:  make(map[string]appwire.PendingMutation),
				BudgetReservations: make(map[string]mutationstore.BudgetReservation),
			}
			ClaimQueueHead(&snapshot, true)
			if err := ReconcileTranscript(&snapshot, map[string]string{"first": tc.turn}, nil); err != nil {
				t.Fatal(err)
			}
			queue, pending := QueueProjection(snapshot)
			if queue.Revision != 7 || !slices.Equal(queue.IDs, tc.wantIDs) || len(pending) != len(tc.wantIDs) {
				t.Fatalf("queue = %+v, pending = %+v", queue, pending)
			}
			if tc.turn == "current" {
				if snapshot.AcceptedTurns != 1 || snapshot.Journal["first"].ProjectionState != appwire.MutationProjectionReflected || pending[0].ClientMutationID != "next" {
					t.Fatalf("recorded claim = %+v, pending = %+v", snapshot, pending)
				}
			} else if snapshot.AcceptedTurns != 0 || snapshot.ActiveTurnID != "" || snapshot.BudgetReservations["first"] != (mutationstore.BudgetReservation{TurnID: "current", Slots: 1}) {
				t.Fatalf("returned claim = %+v", snapshot)
			}
		})
	}
}

func TestQueueResponseFromRecord(t *testing.T) {
	t.Parallel()
	t.Run("with result", func(t *testing.T) {
		resultJSON := `{"receipt":{"client_mutation_id":"cm_1"}}`
		record := mutationstore.Record{
			ClientMutationID:    "cm_1",
			StableQueueEntryIDs: []string{"queue_1"},
			Result:              json.RawMessage(resultJSON),
			ProjectionState:     appwire.MutationProjectionPending,
		}
		resp, err := QueueResponseFromRecord("thread_1", record, appwire.MutationDispositionReplayed)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Receipt.ClientMutationID != "cm_1" {
			t.Fatalf("cmID = %q", resp.Receipt.ClientMutationID)
		}
		if resp.Receipt.Disposition != appwire.MutationDispositionReplayed {
			t.Fatalf("disposition = %v", resp.Receipt.Disposition)
		}
		if resp.Receipt.ThreadID != "thread_1" {
			t.Fatalf("threadID = %q", resp.Receipt.ThreadID)
		}
		if len(resp.Receipt.QueueEntryIDs) != 1 || resp.Receipt.QueueEntryIDs[0] != "queue_1" {
			t.Fatalf("queueEntryIDs = %v", resp.Receipt.QueueEntryIDs)
		}
		if resp.Receipt.ProjectionState != appwire.MutationProjectionPending {
			t.Fatalf("projectionState = %v", resp.Receipt.ProjectionState)
		}
	})
	t.Run("empty result", func(t *testing.T) {
		record := mutationstore.Record{ClientMutationID: "cm_2"}
		resp, err := QueueResponseFromRecord("t", record, appwire.MutationDispositionApplied)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Receipt.ClientMutationID != "cm_2" {
			t.Fatalf("cmID = %q", resp.Receipt.ClientMutationID)
		}
	})
	t.Run("invalid result json", func(t *testing.T) {
		record := mutationstore.Record{Result: json.RawMessage(`invalid`)}
		_, err := QueueResponseFromRecord("t", record, appwire.MutationDispositionApplied)
		if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
}

// TestCovFirstQueueLine covers the preview line's first-line selection.
func TestCovFirstQueueLine(t *testing.T) {
	t.Parallel()
	// No newline — returns full string with trailing CR trimmed.
	if got := firstQueueLine("hello"); got != "hello" {
		t.Fatalf("no newline: got %q", got)
	}

	// With newline — returns first line.
	if got := firstQueueLine("line1\nline2\nline3"); got != "line1" {
		t.Fatalf("with newline: got %q", got)
	}

	// Trailing CR trimmed.
	if got := firstQueueLine("hello\r"); got != "hello" {
		t.Fatalf("trailing CR: got %q", got)
	}

	// Newline + trailing CR on first line.
	if got := firstQueueLine("hello\r\nworld"); got != "hello" {
		t.Fatalf("CR+newline: got %q", got)
	}

	// Empty string.
	if got := firstQueueLine(""); got != "" {
		t.Fatalf("empty: got %q", got)
	}

	// Only newline.
	if got := firstQueueLine("\nrest"); got != "" {
		t.Fatalf("only newline: got %q", got)
	}
}

func TestS2Cov_QueuedEntryPreviewLine(t *testing.T) {
	t.Parallel()
	const caption = "hello world"
	for _, entry := range []Input[testImage]{
		{Text: caption},
		{Text: caption + "\nsecond line"},
		{Text: caption + "\r\nsecond line", Images: []testImage{{}}},
		{Text: caption, Files: []schema.AttachedFile{{Path: "p"}}},
	} {
		if got := entry.PreviewLine(); got != caption {
			t.Errorf("first line of %+v = %q, want %q", entry, got, caption)
		}
	}
}

func TestCovQueuedEntryPreviewLine(t *testing.T) {
	t.Parallel()
	if got := (Input[testImage]{}).PreviewLine(); got != "" {
		t.Fatalf("empty entry: got %q", got)
	}
	entry := Input[testImage]{Images: []testImage{{}}}
	one := entry.PreviewLine()
	if one == "" {
		t.Fatal("missing single image preview")
	}
	for _, blank := range []string{"   ", "  \n  "} {
		entry.Text = blank
		if got := entry.PreviewLine(); got != one {
			t.Errorf("blank caption %q changed the image preview from %q to %q", blank, one, got)
		}
	}
	for _, n := range []int{2, 3} {
		images := Input[testImage]{Images: make([]testImage, n)}.PreviewLine()
		files := Input[testImage]{Files: make([]schema.AttachedFile, n)}.PreviewLine()
		if images == one || images == files || !strings.Contains(images, strconv.Itoa(n)) || !strings.Contains(files, strconv.Itoa(n)) {
			t.Errorf("previews %q and %q do not distinguish %d images from %d files", images, files, n, n)
		}
	}
}

func TestQueuedEntryPreviewLineIntegration(t *testing.T) {
	t.Parallel()
	t.Run("text", func(t *testing.T) {
		preview := Input[testImage]{Text: "first line\nsecond line"}.PreviewLine()
		if preview != "first line" {
			t.Fatalf("preview = %q", preview)
		}
	})
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"single image", 1},
		{"multiple images", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview := Input[testImage]{Images: make([]testImage, tc.n)}.PreviewLine()
			files := Input[testImage]{Files: make([]schema.AttachedFile, tc.n)}.PreviewLine()
			if preview == "" || preview == files {
				t.Fatalf("image preview %q, file preview %q", preview, files)
			}
			var wantCount string
			if tc.n > 1 {
				wantCount = strconv.Itoa(tc.n)
			}
			if count := strings.TrimFunc(preview, func(r rune) bool { return !unicode.IsDigit(r) }); count != wantCount {
				t.Fatalf("count in preview %q = %q, want %q", preview, count, wantCount)
			}
		})
	}
	t.Run("empty", func(t *testing.T) {
		preview := Input[testImage]{}.PreviewLine()
		if preview != "" {
			t.Fatalf("preview = %q", preview)
		}
	})
}

func carrierPending(id, turnID, method, state string) appwire.PendingMutation {
	return appwire.PendingMutation{ClientMutationID: id, TurnID: turnID, Method: method, ExecutionState: state}
}

func carrierSteer(id, turnID string) appwire.PendingMutation {
	return carrierPending(id, turnID, mutationstore.MethodSteer, "accepted")
}

func carrierSingleSnapshot(pending appwire.PendingMutation) *mutationstore.Snapshot {
	return &mutationstore.Snapshot{
		PendingExecutions: mutationstore.PendingExecutions{pending.ClientMutationID: pending},
		SteeringOrder:     []string{pending.ClientMutationID},
	}
}

func carrierSteerSnapshot(mutate func(*mutationstore.Snapshot)) *mutationstore.Snapshot {
	snapshot := carrierSingleSnapshot(carrierSteer("steer", "turn_m1"))
	mutate(snapshot)
	return snapshot
}

func carrierWaitingStartSnapshot(startState, steerTurnID, steerMethod string) *mutationstore.Snapshot {
	return &mutationstore.Snapshot{
		PendingExecutions: mutationstore.PendingExecutions{
			"start": carrierPending("start", "turn_m2", mutationstore.MethodStart, startState),
			"steer": carrierPending("steer", steerTurnID, steerMethod, "accepted"),
		},
		SteeringOrder: []string{"steer"},
	}
}

func TestSteeringCarrierRailOpen(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label    string
		snapshot *mutationstore.Snapshot
		want     bool
	}{
		{label: "unused rail", snapshot: &mutationstore.Snapshot{}, want: true},
		{label: "interrupt fence", snapshot: &mutationstore.Snapshot{InterruptFence: &mutationstore.InterruptFence{}}, want: false},
		{label: "steering hold", snapshot: &mutationstore.Snapshot{SteeringHeld: true}, want: false},
		{
			label:    "accepted start reserved in the active slot",
			snapshot: &mutationstore.Snapshot{ActiveTurnID: "turn_m1", PendingExecutions: mutationstore.PendingExecutions{"start": carrierPending("start", "turn_m1", mutationstore.MethodStart, "accepted")}},
			want:     true,
		},
		{
			label:    "claimed start owns the active slot",
			snapshot: &mutationstore.Snapshot{ActiveTurnID: "turn_m1", PendingExecutions: mutationstore.PendingExecutions{"start": carrierPending("start", "turn_m1", mutationstore.MethodStart, "claimed")}},
			want:     false,
		},
		{label: "unrelated active turn", snapshot: &mutationstore.Snapshot{ActiveTurnID: "turn_m1"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			if got := SteeringCarrierRailOpen(tc.snapshot); got != tc.want {
				t.Fatalf("SteeringCarrierRailOpen() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaimableSteeringCarrier(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label         string
		snapshot      *mutationstore.Snapshot
		inFlight      map[string]string
		parked        bool
		noStartRunner bool
		askPending    bool
		wantID        string
		wantTurnID    string
	}{
		{
			label:    "no pending steering",
			snapshot: &mutationstore.Snapshot{},
		},
		{
			label:    "interrupt fence closes the rail",
			snapshot: carrierSteerSnapshot(func(snapshot *mutationstore.Snapshot) { snapshot.InterruptFence = &mutationstore.InterruptFence{} }),
		},
		{
			label:    "steering hold closes the rail",
			snapshot: carrierSteerSnapshot(func(snapshot *mutationstore.Snapshot) { snapshot.SteeringHeld = true }),
		},
		{
			label:    "occupied active slot closes the rail",
			snapshot: carrierSteerSnapshot(func(snapshot *mutationstore.Snapshot) { snapshot.ActiveTurnID = "turn_m2" }),
		},
		{
			label: "skips missing non-accepted unowned and in-flight entries",
			snapshot: &mutationstore.Snapshot{
				PendingExecutions: mutationstore.PendingExecutions{
					"claimed": carrierPending("claimed", "turn_m2", mutationstore.MethodSteer, "claimed"),
					"empty":   carrierPending("empty", "", mutationstore.MethodSteer, "accepted"),
					"flight":  carrierSteer("flight", "turn_m4"),
					"message": carrierPending("message", "turn_m5", mutationstore.MethodSessionMessage, "accepted"),
					"picked":  carrierSteer("picked", "turn_m6"),
					"later":   carrierSteer("later", "turn_m7"),
				},
				SteeringOrder: []string{"missing", "claimed", "empty", "flight", "message", "picked", "later"},
			},
			inFlight:   map[string]string{"flight": ""},
			askPending: true,
			wantID:     "picked",
			wantTurnID: "turn_m6",
		},
		{
			label:      "session message carries when no question is pending",
			snapshot:   carrierSingleSnapshot(carrierPending("message", "turn_m1", mutationstore.MethodSessionMessage, "accepted")),
			wantID:     "message",
			wantTurnID: "turn_m1",
		},
		{
			label: "daemon steering carries when no client steer is eligible",
			snapshot: func() *mutationstore.Snapshot {
				snapshot := carrierSingleSnapshot(carrierSteer("flight", "turn_m1"))
				snapshot.DaemonSteering = []mutationstore.DaemonSteering{{ID: "daemon", TurnID: "turn_m2", Text: "reminder"}}
				return snapshot
			}(),
			inFlight:   map[string]string{"flight": ""},
			wantID:     "daemon",
			wantTurnID: "turn_m2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			gotID, gotTurnID := ClaimableSteeringCarrier(tc.snapshot, tc.inFlight, tc.parked, tc.noStartRunner, tc.askPending)
			if gotID != tc.wantID || gotTurnID != tc.wantTurnID {
				t.Fatalf("ClaimableSteeringCarrier() = %q, %q, want %q, %q", gotID, gotTurnID, tc.wantID, tc.wantTurnID)
			}
		})
	}
}

func TestClaimableSteeringCarrierWaitingStarts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label         string
		snapshot      *mutationstore.Snapshot
		inFlight      map[string]string
		parked        bool
		noStartRunner bool
		wantID        string
		wantTurnID    string
	}{
		{
			label:    "waiting start blocks a later steer",
			snapshot: carrierWaitingStartSnapshot("accepted", "turn_m3", mutationstore.MethodSteer),
		},
		{
			label:         "no start runner lets the steer carry",
			snapshot:      carrierWaitingStartSnapshot("accepted", "turn_m3", mutationstore.MethodSteer),
			noStartRunner: true,
			wantID:        "steer",
			wantTurnID:    "turn_m3",
		},
		{
			label:      "earlier user steer goes ahead of the start",
			snapshot:   carrierWaitingStartSnapshot("accepted", "turn_m1", mutationstore.MethodSteer),
			wantID:     "steer",
			wantTurnID: "turn_m1",
		},
		{
			label:    "in-flight earlier steer does not go ahead",
			snapshot: carrierWaitingStartSnapshot("accepted", "turn_m1", mutationstore.MethodSteer),
			inFlight: map[string]string{"steer": ""},
		},
		{
			label:    "parked steering does not go ahead",
			snapshot: carrierWaitingStartSnapshot("accepted", "turn_m1", mutationstore.MethodSteer),
			parked:   true,
		},
		{
			label:    "non-user steering does not go ahead",
			snapshot: carrierWaitingStartSnapshot("accepted", "turn_m1", mutationstore.MethodSessionMessage),
		},
		{
			label:    "incorporated start blocks a later steer",
			snapshot: carrierWaitingStartSnapshot("incorporated", "turn_m1", mutationstore.MethodSteer),
		},
		{
			label: "parked start does not block",
			snapshot: func() *mutationstore.Snapshot {
				snapshot := carrierWaitingStartSnapshot("accepted", "turn_m5", mutationstore.MethodSteer)
				snapshot.QueueHeld = true
				snapshot.InputQueue = []mutationstore.QueueEntry{{ClientMutationID: "queue", ID: "queue-1"}}
				snapshot.Journal = map[string]mutationstore.Record{"queue": {StableTurnID: "turn_m1"}}
				return snapshot
			}(),
			wantID:     "steer",
			wantTurnID: "turn_m5",
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			gotID, gotTurnID := ClaimableSteeringCarrier(tc.snapshot, tc.inFlight, tc.parked, tc.noStartRunner, false)
			if gotID != tc.wantID || gotTurnID != tc.wantTurnID {
				t.Fatalf("ClaimableSteeringCarrier() = %q, %q, want %q, %q", gotID, gotTurnID, tc.wantID, tc.wantTurnID)
			}
		})
	}
}

func TestSteeringWaitsAheadOf(t *testing.T) {
	t.Parallel()
	earlierSteer := carrierSteer("steer", "turn_m1")
	cases := []struct {
		label    string
		snapshot *mutationstore.Snapshot
		inFlight map[string]string
		parked   bool
		turnID   string
		want     bool
	}{
		{label: "unordered turn id", snapshot: carrierSingleSnapshot(earlierSteer), turnID: "legacy", want: false},
		{label: "earlier accepted user steer", snapshot: carrierSingleSnapshot(earlierSteer), turnID: "turn_m2", want: true},
		{label: "earlier promoted steer", snapshot: carrierSingleSnapshot(carrierPending("steer", "turn_m1", mutationstore.MethodPromote, "accepted")), turnID: "turn_m2", want: true},
		{label: "later steer", snapshot: carrierSingleSnapshot(carrierSteer("steer", "turn_m3")), turnID: "turn_m2", want: false},
		{label: "in-flight steer", snapshot: carrierSingleSnapshot(earlierSteer), inFlight: map[string]string{"steer": ""}, turnID: "turn_m2", want: false},
		{label: "unaccepted steer", snapshot: carrierSingleSnapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSteer, "claimed")), turnID: "turn_m2", want: false},
		{label: "non-user steer", snapshot: carrierSingleSnapshot(carrierPending("steer", "turn_m1", mutationstore.MethodSessionMessage, "accepted")), turnID: "turn_m2", want: false},
		{label: "parked rail", snapshot: carrierSingleSnapshot(earlierSteer), parked: true, turnID: "turn_m2", want: false},
		{
			label: "closed rail",
			snapshot: func() *mutationstore.Snapshot {
				snapshot := carrierSingleSnapshot(earlierSteer)
				snapshot.InterruptFence = &mutationstore.InterruptFence{}
				return snapshot
			}(),
			turnID: "turn_m2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			if got := SteeringWaitsAheadOf(tc.snapshot, tc.inFlight, tc.parked, tc.turnID); got != tc.want {
				t.Fatalf("SteeringWaitsAheadOf() = %v, want %v", got, tc.want)
			}
		})
	}
	startSnapshot := carrierSingleSnapshot(earlierSteer)
	if !SteeringWaitsAheadOfStart(startSnapshot, nil, false, carrierPending("start", "turn_m2", mutationstore.MethodStart, "accepted")) {
		t.Fatal("SteeringWaitsAheadOfStart() = false for an accepted start behind an earlier steer, want true")
	}
	if SteeringWaitsAheadOfStart(startSnapshot, nil, false, carrierPending("start", "turn_m2", mutationstore.MethodStart, "incorporated")) {
		t.Fatal("SteeringWaitsAheadOfStart() = true for an incorporated start, want false")
	}
}
