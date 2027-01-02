package server

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestServerAppWireReasoningEffortSet(t *testing.T) {
	for _, tc := range []struct {
		name          string
		effort        string
		installHook   bool
		ladder        []string
		wantErr       bool
		wantCalled    bool
		wantEffortGot string
	}{
		{name: "trimmed value reaches the hook", effort: "  high  ", installHook: true, wantCalled: true, wantEffortGot: "high"},
		{name: "unknown effort is rejected before the hook", effort: "hihg", installHook: true, wantErr: true},
		{name: "off normalizes to none", effort: "off", installHook: true, wantCalled: true, wantEffortGot: "none"},
		{name: "unwired func is unavailable", effort: "high", wantErr: true},
		// A level the session's own model advertises (outside the fixed six
		// tiers, e.g. gpt-6.3-astra's "persistent") is accepted when the
		// levels hook vouches for it, and refused without one: the daemon that
		// knows the session supplies the ladder, and a bare server keeps the
		// strict typo guard.
		{name: "a ladder-advertised level outside the tiers reaches the hook", effort: "persistent", installHook: true,
			ladder: []string{"persistent", "low", "medium", "high"}, wantCalled: true, wantEffortGot: "persistent"},
		{name: "a ladder-only level with no levels hook is rejected", effort: "persistent", installHook: true, wantErr: true},
		{name: "a ladder-only level the hooked ladder omits is rejected", effort: "persistent", installHook: true,
			ladder: []string{"low", "medium", "high"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(ServerConfig{})
			var got string
			called := false
			if tc.installHook {
				s.SetReasoningEffortFunc(func(e string) error { got = e; called = true; return nil })
			}
			if tc.ladder != nil {
				s.SetReasoningEffortLevelsFunc(func() []string { return tc.ladder })
			}
			conn := newAppWireTestConn(t, s)
			msg := conn.send(appwire.MethodThreadReasoningEffortSet, appwire.ThreadReasoningEffortSetParams{ReasoningEffort: tc.effort})
			if tc.wantErr {
				if msg.Kind() != appwire.MessageError {
					t.Fatalf("got %v (%+v), want error", msg.Kind(), msg.Response)
				}
				if called {
					t.Fatal("the setter must not be called for an invalid or unavailable value")
				}
				return
			}
			if msg.Kind() != appwire.MessageResponse {
				t.Fatalf("got %v (%+v), want response", msg.Kind(), msg.Error)
			}
			if tc.wantCalled && !called {
				t.Fatal("reasoning-effort func was not called")
			}
			if tc.wantCalled && got != tc.wantEffortGot {
				t.Fatalf("func got %q, want %q", got, tc.wantEffortGot)
			}
		})
	}
}
