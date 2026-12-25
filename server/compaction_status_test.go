package server

import (
	"slices"
	"testing"

	"primeradiant.com/evener/appwire"
)

// A turn and a requested compaction can overlap. The thread rests when both are
// over, whichever ends first, and a session that no longer serves the thread
// says nothing about it.
func TestThreadRestsOnceTurnAndCompactionAreOver(t *testing.T) {
	compact := func(on bool) func(*Server) { return func(s *Server) { s.SetCompacting("th", on) } }
	startTurn := func(s *Server) { s.SetProcessingTurn("turn") }
	endTurn := func(s *Server) { s.SetProcessing(false) }
	const active, idle = appwire.ThreadStatusActive, appwire.ThreadStatusIdle
	for name, tc := range map[string]struct {
		steps []func(*Server)
		want  []string
	}{
		"turn ends first":       {[]func(*Server){compact(true), startTurn, endTurn, compact(false)}, []string{active, active, active, idle}},
		"compaction ends first": {[]func(*Server){compact(true), startTurn, compact(false), endTurn}, []string{active, active, idle}},
		"another session":       {[]func(*Server){func(s *Server) { s.SetCompacting("replaced", true) }}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewServer(ServerConfig{AppReplaySize: 100})
			setAppIdentity(t, s, "local", "th")
			for _, step := range tc.steps {
				step(s)
			}
			var got []string
			for _, status := range statusNotifications(t, s, "th") {
				got = append(got, status.Status.Type)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("published statuses = %v, want %v", got, tc.want)
			}
			if read := s.appThread().Status.Type; read != idle {
				t.Errorf("thread reads %q at the end, want idle", read)
			}
		})
	}
}
