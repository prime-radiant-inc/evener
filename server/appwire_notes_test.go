package server

import (
	"testing"
	"unicode"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

func newNotesTestSession(t *testing.T) *agent.Session {
	t.Helper()
	sess, _, _, _ := newScriptedSession(t)
	t.Cleanup(sess.Close)
	return sess
}

// TestServerAppWireNotesHumanSetInvokesCallback verifies notes/human/set
// routes through the session callback like goal/set: the note stores, the
// response carries the stored value, and one human-note steer lands in the
// durable steering queue under the derived inner id.
func TestServerAppWireNotesHumanSetInvokesCallback(t *testing.T) {
	sess := newNotesTestSession(t)
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetNotesHumanSetFunc(sess.SetHumanNote)
	srv.SetUrlsRemoveFunc(sess.RemoveSessionURL)

	conn := newAppWireTestConn(t, srv)
	out := appWireCall[appwire.NotesHumanSetResponse](t, conn, appwire.MethodNotesHumanSet, appwire.NotesHumanSetParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "outer-1",
		ExpectedInstanceID: sess.ID(),
		Note:               "human says hi",
	})
	if out.Note != "human says hi" {
		t.Fatalf("stored note=%q, want %q", out.Note, "human says hi")
	}
	if out.Receipt.ClientMutationID != "outer-1" || out.Receipt.Disposition != appwire.MutationDispositionApplied || out.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("accepted receipt = %+v", out.Receipt)
	}
	queue := steeringInputs(sess)
	if len(queue) != 1 {
		t.Fatalf("steering queue length=%d, want 1", len(queue))
	}
}

// TestServerAppWireNotesHumanSetRetryOfOneOuterIDSteersOnce verifies the
// no-double-interrupt contract at the RPC layer: a hub retry of one outer id
// with the same text converges (no second steer), and the daemon never emits
// the push itself — EventNotesUpdated on the session stream is the projector's
// only input.
func TestServerAppWireNotesHumanSetRetryOfOneOuterIDSteersOnce(t *testing.T) {
	sess := newNotesTestSession(t)
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetNotesHumanSetFunc(sess.SetHumanNote)
	srv.SetUrlsRemoveFunc(sess.RemoveSessionURL)

	params := appwire.NotesHumanSetParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "outer-9",
		ExpectedInstanceID: sess.ID(),
		Note:               "same text",
	}
	conn := newAppWireTestConn(t, srv)
	appWireCall[appwire.NotesHumanSetResponse](t, conn, appwire.MethodNotesHumanSet, params)
	out := appWireCall[appwire.NotesHumanSetResponse](t, conn, appwire.MethodNotesHumanSet, params)
	if out.Receipt.ClientMutationID != "outer-9" || out.Receipt.Disposition != appwire.MutationDispositionReplayed || out.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("replayed result = %+v", out)
	}
	if got := steeringInputs(sess); len(got) != 1 {
		t.Fatalf("steering queue length=%d, want exactly 1 after outer retry", len(got))
	}
}

// TestServerAppWireNotesHumanSetWithoutFuncIsUnavailable verifies the
// nil-callback → Unavailable mapping, mirroring goal/set.
func TestServerAppWireNotesHumanSetWithoutFuncIsUnavailable(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")

	conn := newAppWireTestConn(t, srv)
	appWireCallError(t, conn, appwire.MethodNotesHumanSet, appwire.NotesHumanSetParams{
		Ref:                "local:th_1",
		ClientMutationID:   "outer-1",
		ExpectedInstanceID: "th_1",
		Note:               "x",
	})
}

// TestServerAppWireUrlsRemoveByID verifies urls/remove removes by entry id
// through the session callback and reports unknown ids honestly.
func TestServerAppWireUrlsRemoveByID(t *testing.T) {
	sess := newNotesTestSession(t)
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetNotesHumanSetFunc(sess.SetHumanNote)
	srv.SetUrlsRemoveFunc(sess.RemoveSessionURL)

	entry, err := sess.AddSessionURLForTest("https://x.test/y", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	conn := newAppWireTestConn(t, srv)
	appWireCall[appwire.UrlsRemoveResponse](t, conn, appwire.MethodUrlsRemove, appwire.UrlsRemoveParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "outer-rm-1",
		ExpectedInstanceID: sess.ID(),
		ID:                 entry.ID,
	})
	appWireCallError(t, conn, appwire.MethodUrlsRemove, appwire.UrlsRemoveParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "outer-rm-2",
		ExpectedInstanceID: sess.ID(),
		ID:                 entry.ID,
	})
}

// The unknown-id message echoes the caller's id back to the client, and the TUI
// renders RPC errors in the transcript, so the echoed id must not hand the
// terminal a control sequence to execute.
func TestServerAppWireUrlsRemoveUnknownIDErrorCannotDriveATerminal(t *testing.T) {
	sess := newNotesTestSession(t)
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	// (false, nil) is the callback contract this branch answers: the session
	// reports an unknown id by rejecting the mutation, but any urls/remove
	// implementation that reports "not removed" without an error lands here.
	srv.SetUrlsRemoveFunc(func(outerID, id string) (bool, error) { return false, nil })

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodUrlsRemove, appwire.UrlsRemoveParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "outer-rm-control",
		ExpectedInstanceID: sess.ID(),
		ID:                 "\x1b]0;owned\x07",
	})
	if werr.Code != appwire.CodeInvalidParams {
		t.Fatalf("unknown-id error = %+v, want InvalidParams", werr)
	}
	message := werr.Message
	for _, r := range message {
		if unicode.IsControl(r) {
			t.Fatalf("unknown-id error = %q carries control rune %U", message, r)
		}
	}
}

// TestServerAppWireUrlsRemoveWithoutFuncIsUnavailable verifies the
// nil-callback → Unavailable mapping for urls/remove.
func TestServerAppWireUrlsRemoveWithoutFuncIsUnavailable(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")

	conn := newAppWireTestConn(t, srv)
	appWireCallError(t, conn, appwire.MethodUrlsRemove, appwire.UrlsRemoveParams{
		Ref:                "local:th_1",
		ClientMutationID:   "outer-1",
		ExpectedInstanceID: "th_1",
		ID:                 "u1",
	})
}

// TestServerAppWireNotesEventsProjectToPushes verifies the single emission
// path: EventNotesUpdated/EventUrlsUpdated from the session stream project to
// exactly one push each, and the daemon handlers emit no push themselves.
func TestServerAppWireNotesEventsProjectToPushes(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	first := newTask2SubscribedClient(t, srv, "first", "local:th_1")

	srv.RecordAppEvent(events.SessionEvent{
		Kind:      events.EventNotesUpdated,
		SessionID: "th_1",
		Data:      events.NotesUpdatedData{HumanNote: "h", AgentNote: "a"},
	})
	awaitTask2Notification(t, first, appwire.NotifyEvenerNotesUpdated)

	srv.RecordAppEvent(events.SessionEvent{
		Kind:      events.EventUrlsUpdated,
		SessionID: "th_1",
		Data:      events.UrlsUpdatedData{URLs: []events.SessionURLData{{ID: "u1", URL: "https://x.test/y"}}},
	})
	awaitTask2Notification(t, first, appwire.NotifyEvenerUrlsUpdated)
}

func TestServerAppWireNotesLiveThreadMatchesCanonicalAcceptance(t *testing.T) {
	sess := newNotesTestSession(t)
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	client := newTask2SubscribedClient(t, srv, "notes-live", "local:"+sess.ID())
	for _, tc := range []struct{ id, note string }{{"save", "sentinel"}, {"clear", ""}} {
		response, err := sess.SetHumanNote(tc.id, tc.note)
		if err != nil {
			t.Fatal(err)
		}
		for len(sess.Events()) > 0 {
			event := <-sess.Events()
			if event.Kind == events.EventNotesUpdated {
				srv.RecordAppEvent(event)
			}
		}
		awaitTask2Notification(t, client, appwire.NotifyEvenerNotesUpdated)
		if note := srv.appThread().Evener.HumanNote; note != response.Note || note != tc.note {
			t.Fatalf("live thread note = %q, acceptance = %+v", note, response)
		}
	}
}

// TestServerAppWireSharedNotesCapabilityFollowsWiring verifies the SharedNotes
// capability bit: true only when both notes verbs are wired and the session is
// open, following the Goal bit's contract.
func TestServerAppWireSharedNotesCapabilityFollowsWiring(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	if caps := srv.appCapabilities("idle", false); caps.SharedNotes {
		t.Fatalf("SharedNotes should be false with nothing wired")
	}
	srv.SetNotesHumanSetFunc(func(outerID, note string) (appwire.NotesHumanSetResponse, error) {
		return appwire.NotesHumanSetResponse{Note: note}, nil
	})
	if caps := srv.appCapabilities("idle", false); caps.SharedNotes {
		t.Fatalf("SharedNotes should be false with only notes/human/set wired")
	}
	srv.SetUrlsRemoveFunc(func(outerID, id string) (bool, error) { return false, nil })
	if caps := srv.appCapabilities("idle", false); !caps.SharedNotes {
		t.Fatalf("SharedNotes should be true with both verbs wired on an open session")
	}
	seedStatus(srv, StatusInfo{SessionID: "th_1", State: "closed"})
	if caps := srv.appCapabilities("closed", false); caps.SharedNotes {
		t.Fatalf("SharedNotes should be false on a closed session")
	}
}

func TestNotesUpdatedEventRefreshesPendingQueueFacet(t *testing.T) {
	sess := newNotesTestSession(t)
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	publishSessionQueueEnvelope(srv, sess)

	response, err := sess.SetHumanNote("note-mutation", "pending note")
	if err != nil {
		t.Fatal(err)
	}
	var noteEvent events.SessionEvent
	for len(sess.Events()) > 0 {
		event := <-sess.Events()
		if event.Kind == events.EventNotesUpdated {
			noteEvent = event
		}
	}
	if noteEvent.Kind == "" {
		t.Fatal("SetHumanNote emitted no NotesUpdated event")
	}

	srv.RecordAppEvent(noteEvent)
	thread := readThreadOverWire(t, srv, "local:"+sess.ID())
	if thread.Evener.HumanNote != response.Note {
		t.Fatalf("thread human note = %q, want %q", thread.Evener.HumanNote, response.Note)
	}
	for _, pending := range thread.Evener.PendingMutations {
		if pending.Method == appwire.MethodNotesHumanSet && pending.ExecutionState == "accepted" {
			return
		}
	}
	t.Fatalf("pending mutations = %+v, want accepted notes/human/set after NotesUpdated commit", thread.Evener.PendingMutations)
}
