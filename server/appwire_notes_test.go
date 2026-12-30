package server

import (
	"context"
	"errors"
	"testing"
	"unicode"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

func newNotesTestSession(t *testing.T) *agent.Session {
	t.Helper()
	sess, _, _, _ := newScriptedSession(t)
	t.Cleanup(sess.Close)
	return sess
}

func newNotesTestServer(t *testing.T, sess *agent.Session) *Server {
	t.Helper()
	srv := newIdentifiedTestServer(t, "local", sess.ID())
	srv.SetNotesHumanSetFunc(sess.SetHumanNote)
	srv.SetUrlsRemoveFunc(sess.RemoveSessionURL)
	return srv
}

// TestServerAppWireNotesHumanSetInvokesCallback verifies notes/human/set
// routes through the session callback like goal/set: the note stores, the
// response carries the stored value, and one human-note steer lands in the
// durable steering queue under the derived inner id.
func TestServerAppWireNotesHumanSetInvokesCallback(t *testing.T) {
	sess := newNotesTestSession(t)
	srv := newNotesTestServer(t, sess)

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
	srv := newNotesTestServer(t, sess)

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
	srv := newIdentifiedTestServer(t, "local", "th_1")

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
	srv := newNotesTestServer(t, sess)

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
	srv := newIdentifiedTestServer(t, "local", sess.ID())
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
	srv := newIdentifiedTestServer(t, "local", "th_1")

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
	srv := newIdentifiedTestServer(t, "local", "th_1")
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
	srv := newIdentifiedTestServer(t, "local", sess.ID())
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
	srv := newIdentifiedTestServer(t, "local", "th_1")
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
	srv := newIdentifiedTestServer(t, "local", sess.ID())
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

// TestServerAppWireNotesAndURLsRejectStaleInstance covers both shared-notes
// mutations: a delayed old-generation request after thread/clear replaces the
// instance must not store or steer on the replacement session.
func TestServerAppWireNotesAndURLsRejectStaleInstance(t *testing.T) {
	type staleCase struct {
		name    string
		method  string
		params  any
		install func(*Server, *int)
	}
	for _, tc := range []staleCase{
		{
			name:   "notes/human/set",
			method: appwire.MethodNotesHumanSet,
			params: appwire.NotesHumanSetParams{
				Ref: "local:old", ClientMutationID: "notes-old", ExpectedInstanceID: "old", Note: "late write",
			},
			install: func(srv *Server, calls *int) {
				srv.SetNotesHumanSetFunc(func(_, note string) (appwire.NotesHumanSetResponse, error) {
					*calls++
					return appwire.NotesHumanSetResponse{Note: note}, nil
				})
			},
		},
		{
			name:   "urls/remove",
			method: appwire.MethodUrlsRemove,
			params: appwire.UrlsRemoveParams{
				Ref: "local:old", ClientMutationID: "urls-old", ExpectedInstanceID: "old", ID: "u1",
			},
			install: func(srv *Server, calls *int) {
				srv.SetUrlsRemoveFunc(func(_, _ string) (bool, error) {
					*calls++
					return true, nil
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIdentifiedTestServer(t, "local", "old")
			prepared, err := PrepareAppIdentityForRef("local", "new", "local:old", "")
			if err != nil {
				t.Fatalf("prepare replacement: %v", err)
			}
			srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
			calls := 0
			tc.install(srv, &calls)

			werr := appWireCallError(t, newAppWireTestConn(t, srv), tc.method, tc.params)
			data := wireErrorData(t, werr)
			if data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.RetryDisposition != appwire.RetryDispositionNone {
				t.Fatalf("old-generation %s error data = %#v, want notAccepted", tc.name, werr.Data)
			}
			if calls != 0 {
				t.Fatalf("old-generation %s callback calls = %d, want 0", tc.name, calls)
			}
		})
	}
}

// TestServerAppWireNotesMutationFencedWhileClearReplaces mirrors
// TestServerAppWireThreadClearFencesTurnMutationWhileReplacing for the notes
// verbs: while thread/clear holds the write gate, a notes/human/set and a
// urls/remove are both refused before their callbacks run.
func TestServerAppWireNotesMutationFencedWhileClearReplaces(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "old")
	entered := make(chan struct{})
	release := make(chan struct{})
	srv.SetClearFunc(func(_ context.Context, _ appwire.ThreadClearParams) error {
		close(entered)
		<-release
		prepared, err := PrepareAppIdentityForRef("local", "new", "local:old", "")
		if err != nil {
			return err
		}
		srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
		return nil
	})
	notesCalls, urlsCalls := 0, 0
	srv.SetNotesHumanSetFunc(func(outerID, note string) (appwire.NotesHumanSetResponse, error) {
		notesCalls++
		return appwire.NotesHumanSetResponse{Note: note}, nil
	})
	srv.SetUrlsRemoveFunc(func(outerID, id string) (bool, error) {
		urlsCalls++
		return true, nil
	})

	clearConn := newAppWireTestConn(t, srv)
	clearResult := make(chan appwire.Message, 1)
	go func() {
		clearResult <- clearConn.send(appwire.MethodThreadClear, appwire.ThreadClearParams{
			Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old",
		})
	}()
	testwait.Receive(t, "the clear to enter its callback", entered)

	conn := newAppWireTestConn(t, srv)
	for _, req := range []struct {
		name   string
		method string
		params any
	}{
		{"notes/human/set", appwire.MethodNotesHumanSet, appwire.NotesHumanSetParams{
			Ref: "local:old", ClientMutationID: "notes-1", ExpectedInstanceID: "old", Note: "late",
		}},
		{"urls/remove", appwire.MethodUrlsRemove, appwire.UrlsRemoveParams{
			Ref: "local:old", ClientMutationID: "urls-1", ExpectedInstanceID: "old", ID: "u1",
		}},
	} {
		werr := appWireCallError(t, conn, req.method, req.params)
		if data := wireErrorData(t, werr); data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
			t.Fatalf("%s error data = %#v, want named notAccepted mutation", req.name, werr.Data)
		}
	}
	if notesCalls != 0 || urlsCalls != 0 {
		t.Fatalf("notes/url callback calls = %d/%d, want 0/0", notesCalls, urlsCalls)
	}

	close(release)
	if msg := <-clearResult; msg.Kind() != appwire.MessageResponse {
		t.Fatalf("clear: %+v", msg.Error)
	}
}

// TestAppWireNotesPayloadMismatchIsInvalidRequest mirrors
// TestAppWireMutationPayloadMismatchIsInvalidRequest for the notes verbs: a
// reused outer ID with different input yields an InvalidRequest wire error
// (via NormalizeClientMutationError at the daemon boundary), and the stored
// note is untouched.
func TestAppWireNotesPayloadMismatchIsInvalidRequest(t *testing.T) {
	sess := newNotesTestSession(t)
	srv := newNotesTestServer(t, sess)

	conn := newAppWireTestConn(t, srv)
	params := appwire.NotesHumanSetParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "reused-notes-id",
		ExpectedInstanceID: sess.ID(),
		Note:               "first note",
	}
	first := appWireResponse(t, conn, appwire.MethodNotesHumanSet, params)
	if first.Kind() != appwire.MessageResponse {
		t.Fatalf("first response kind = %v, error = %#v", first.Kind(), first.Error)
	}
	params.Note = "different note"
	mismatch := conn.send(appwire.MethodNotesHumanSet, params)
	if mismatch.Kind() != appwire.MessageError || mismatch.Error.Error.Code != appwire.CodeInvalidRequest {
		t.Fatalf("mismatch response = %#v, want InvalidRequest", mismatch)
	}
	if got := sess.HumanNoteForTest(); got != "first note" {
		t.Fatalf("stored note after mismatch = %q, want %q", got, "first note")
	}
}

// TestAppWireUrlsPayloadMismatchIsInvalidRequest is the urls/remove half of
// the K3 contract: a reused outer ID naming a different entry id yields an
// InvalidRequest wire error, and the URL list is untouched.
func TestAppWireUrlsPayloadMismatchIsInvalidRequest(t *testing.T) {
	sess := newNotesTestSession(t)
	a, err := sess.AddSessionURLForTest("https://x.test/a", "")
	if err != nil {
		t.Fatalf("add a: %v", err)
	}
	b, err := sess.AddSessionURLForTest("https://x.test/b", "")
	if err != nil {
		t.Fatalf("add b: %v", err)
	}
	srv := newNotesTestServer(t, sess)

	conn := newAppWireTestConn(t, srv)
	params := appwire.UrlsRemoveParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "reused-urls-id",
		ExpectedInstanceID: sess.ID(),
		ID:                 a.ID,
	}
	first := appWireResponse(t, conn, appwire.MethodUrlsRemove, params)
	if first.Kind() != appwire.MessageResponse {
		t.Fatalf("first response kind = %v, error = %#v", first.Kind(), first.Error)
	}
	params.ID = b.ID
	mismatch := conn.send(appwire.MethodUrlsRemove, params)
	if mismatch.Kind() != appwire.MessageError || mismatch.Error.Error.Code != appwire.CodeInvalidRequest {
		t.Fatalf("mismatch response = %#v, want InvalidRequest", mismatch)
	}
	if got := sess.SessionURLsForTest(); len(got) != 1 || got[0].ID != b.ID {
		t.Fatalf("url list after mismatch = %+v, want only b", got)
	}
}

// TestAppWireNotesPersistenceFailureCarriesMutationMetadata mirrors
// TestAppWireMutationPersistenceFailureCanRecoverInProcess for the notes
// verbs: a callback persistence failure surfaces the blocked-retry metadata
// (outcome unknown, mutation ID attached), and the retry applies.
func TestAppWireNotesPersistenceFailureCarriesMutationMetadata(t *testing.T) {
	sess := newNotesTestSession(t)
	attempts := 0
	srv := newIdentifiedTestServer(t, "local", sess.ID())
	srv.SetNotesHumanSetFunc(func(outerID, note string) (appwire.NotesHumanSetResponse, error) {
		attempts++
		if attempts == 1 {
			return appwire.NotesHumanSetResponse{}, errors.New("journal write failed")
		}
		return sess.SetHumanNote(outerID, note)
	})
	srv.SetUrlsRemoveFunc(sess.RemoveSessionURL)

	conn := newAppWireTestConn(t, srv)
	params := appwire.NotesHumanSetParams{
		Ref:                "local:" + sess.ID(),
		ClientMutationID:   "recover-notes-after-persistence",
		ExpectedInstanceID: sess.ID(),
		Note:               "apply after recovery",
	}
	failed := conn.send(appwire.MethodNotesHumanSet, params)
	if failed.Kind() != appwire.MessageError {
		t.Fatalf("persistence response kind = %v, want error", failed.Kind())
	}
	data, ok := failed.Error.Error.Data.(appwire.ErrorData)
	if !ok ||
		data.EvenerErrorInfo != appwire.ErrorMutationOutcomeUnknown ||
		data.ClientMutationID != params.ClientMutationID ||
		data.MutationOutcome != appwire.MutationOutcomeUnknown ||
		data.RetryDisposition != appwire.RetryDispositionBlocked ||
		data.Cause != "persistenceUnavailable" {
		t.Fatalf("persistence error = %#v, want blocked-retry metadata with the mutation ID", failed.Error.Error)
	}
	recovered := appWireCall[appwire.NotesHumanSetResponse](t, conn, appwire.MethodNotesHumanSet, params)
	if out := recovered; out.Note != "apply after recovery" {
		t.Fatalf("recovery note = %q, want %q", out.Note, "apply after recovery")
	}
}
