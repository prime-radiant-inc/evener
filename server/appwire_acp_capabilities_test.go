package server

import (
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
