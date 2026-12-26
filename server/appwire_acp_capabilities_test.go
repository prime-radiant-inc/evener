package server

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestACPThreadAdvertisesOnlyLiveHarnessControls(t *testing.T) {
	s := NewServer(ServerConfig{ACPHarness: "pi"})
	defer s.Close()
	s.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{Start: func(appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		return appwire.TurnStartResponse{}, nil
	}})
	thread := s.appThread()
	caps := thread.Evener.Capabilities
	if thread.Evener.Harness != "pi" || !caps.Send || !caps.WindowRead || caps.Steer || caps.SkillInput || caps.Goal || caps.AskFence {
		t.Fatalf("unexpected runtime or capabilities: %q %+v", thread.Evener.Harness, caps)
	}
	s.SetACPHarnessFailure("fixture")
	stopped := s.appThread()
	if stopped.Evener.Capabilities.Send || !stopped.Evener.Capabilities.WindowRead || stopped.Status.Type != appwire.ThreadStatusSystemError || stopped.Evener.Failure == nil {
		t.Fatalf("unexpected stopped ACP thread: %+v", stopped)
	}
}

// wireACPNotes installs both shared-notes verbs, the seam pair an opted-in ACP
// root exposes over its app RPCs.
func wireACPNotes(t *testing.T, s *Server) {
	t.Helper()
	s.SetNotesHumanSetFunc(func(string, string) (appwire.NotesHumanSetResponse, error) {
		return appwire.NotesHumanSetResponse{}, nil
	})
	s.SetUrlsRemoveFunc(func(string, string) (bool, error) { return false, nil })
}

func TestACPHarnessDiagnosticServesThreadRead(t *testing.T) {
	s := NewServer(ServerConfig{ACPHarness: "pi"})
	defer s.Close()
	s.SetACPHarnessFailure("fixture")
	s.SetACPHarnessDiagnostic(&appwire.HarnessDiagnostic{Class: "exited"}, "rendered detail")
	thread := s.appThread()
	if thread.Evener.HarnessFailure == nil || thread.Evener.HarnessFailure.Class != "exited" {
		t.Fatalf("thread read lacks the harness failure: %+v", thread.Evener.HarnessFailure)
	}
	if thread.Evener.HarnessFailureText != "rendered detail" {
		t.Fatalf("thread read lacks the harness failure text: %q", thread.Evener.HarnessFailureText)
	}
	if thread.Status.Type != appwire.ThreadStatusSystemError {
		t.Fatalf("status = %q, want systemError", thread.Status.Type)
	}
}

func TestHarnessFailureStaysOffThreadList(t *testing.T) {
	s := NewServer(ServerConfig{ACPHarness: "pi"})
	defer s.Close()
	s.SetACPHarnessFailure("fixture")
	s.SetACPHarnessDiagnostic(&appwire.HarnessDiagnostic{Class: "exited"}, "rendered detail")
	list, err := s.handleAppThreadList(context.Background(), appwire.ThreadListParams{})
	if err != nil || len(list.Data) == 0 {
		t.Fatalf("thread/list: %v, %d rows", err, len(list.Data))
	}
	if row := list.Data[0]; row.Evener.HarnessFailure != nil || row.Evener.HarnessFailureText != "" {
		t.Fatalf("list row carries the harness failure: %+v %q", row.Evener.HarnessFailure, row.Evener.HarnessFailureText)
	}
}

// A diagnostic that publishes while a turn runs announces the status a read
// serves, not the worker's stored state, which stays idle until the turn settles.
func TestACPHarnessDiagnosticAnnouncesProjectedStatusMidTurn(t *testing.T) {
	s := NewServer(ServerConfig{ACPHarness: "pi"})
	defer s.Close()
	setAppIdentity(t, s, "local", "th_1")
	s.SetProcessingTurn("t1")
	cursor := s.appNotifier.CurrentSequence()
	s.SetACPHarnessDiagnostic(&appwire.HarnessDiagnostic{Class: "exited"}, "rendered detail")
	statuses := statusNotificationsAfter(t, s, cursor, "th_1")
	if len(statuses) != 1 {
		t.Fatalf("diagnostic published %d status frames, want 1: %+v", len(statuses), statuses)
	}
	if want := s.appThread().Status.Type; statuses[0].Status.Type != want || want != appwire.ThreadStatusActive {
		t.Fatalf("announced status %q, read status %q, want both active", statuses[0].Status.Type, want)
	}
	if statuses[0].ActiveTurnID != "t1" {
		t.Fatalf("announced activeTurnId = %q, want t1", statuses[0].ActiveTurnID)
	}
}

// TestACPThreadSharedNotesCapability tables the wiring and failure cases for
// the SharedNotes advertisement.
// SharedNotes is withheld only for a closed root; a harness failure leaves it advertised while both verbs are wired.
func TestACPThreadSharedNotesCapability(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*testing.T, *Server)
		status    string
		want      bool
	}{
		{
			name:      "advertises with both verbs wired",
			configure: func(t *testing.T, s *Server) { wireACPNotes(t, s) },
			status:    appwire.ThreadStatusIdle,
			want:      true,
		},
		{
			name: "withholds with one verb missing",
			configure: func(_ *testing.T, s *Server) {
				s.SetNotesHumanSetFunc(func(string, string) (appwire.NotesHumanSetResponse, error) {
					return appwire.NotesHumanSetResponse{}, nil
				})
			},
			status: appwire.ThreadStatusIdle,
			want:   false,
		},
		{
			name: "advertises on harness failure",
			configure: func(t *testing.T, s *Server) {
				wireACPNotes(t, s)
				s.SetACPHarnessFailure("fixture")
			},
			status: appwire.ThreadStatusSystemError,
			want:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(ServerConfig{ACPHarness: "fixture"})
			defer s.Close()
			tc.configure(t, s)
			if caps := s.appCapabilities(tc.status, false); caps.SharedNotes != tc.want {
				t.Fatalf("ACP thread capabilities %+v SharedNotes=%v, want %v", caps, caps.SharedNotes, tc.want)
			}
		})
	}
}

// TestACPHarnessUpdatesAskOpenClientsToReread tables the resync published for
// a diagnostic and for a harness failure.
func TestACPHarnessUpdatesAskOpenClientsToReread(t *testing.T) {
	cases := []struct {
		name   string
		update func(*Server)
	}{
		{
			name: "diagnostic",
			update: func(s *Server) {
				s.SetACPHarnessDiagnostic(&appwire.HarnessDiagnostic{Class: "exited"}, "rendered detail")
			},
		},
		{
			name:   "failure",
			update: func(s *Server) { s.SetACPHarnessFailure("fixture") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(ServerConfig{ACPHarness: "pi"})
			defer s.Close()
			setAppIdentity(t, s, "local", "th_1")
			cursor := s.appNotifier.CurrentSequence()
			tc.update(s)
			resyncs := 0
			for _, n := range s.AppNotificationsAfter(cursor, "th_1") {
				if n.Notification.Method != appwire.NotifyEvenerThreadResync {
					continue
				}
				if p := notificationParams[appwire.ThreadResyncParams](t, n); p.ThreadID != "th_1" || p.Ref != "local:th_1" {
					t.Fatalf("resync targets %+v", p)
				}
				resyncs++
			}
			if resyncs != 1 {
				t.Fatalf("published %d resyncs, want 1", resyncs)
			}
		})
	}
}
