package server

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestAppThreadReportsAwaitingAndSendCapability(t *testing.T) {
	srv := NewServer(ServerConfig{})
	srv.SetState("awaiting")
	srv.SetProcessing(false)
	got := srv.appThread()
	if got.Status.Type != appwire.ThreadStatusAwaiting {
		t.Fatalf("Status = %q, want awaiting", got.Status.Type)
	}
	if !got.Evener.Capabilities.Send {
		t.Fatal("Send capability must be true for an awaiting session")
	}
	if s := appStatus(got.Status.Type, false); s != appwire.ThreadStatusAwaiting {
		t.Fatalf("appStatus(awaiting,false) = %q", s)
	}
}
