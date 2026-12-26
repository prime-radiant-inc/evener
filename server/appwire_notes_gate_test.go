package server

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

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
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("clear did not enter callback")
	}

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
