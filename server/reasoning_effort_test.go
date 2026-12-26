package server

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestHandleAppThreadReasoningEffortSet_CallsFuncWithTrimmedValue(t *testing.T) {
	s := NewServer(ServerConfig{})
	var got string
	called := false
	s.SetReasoningEffortFunc(func(e string) error { got = e; called = true; return nil })

	if _, err := s.handleAppThreadReasoningEffortSet(context.Background(), appwire.ThreadReasoningEffortSetParams{ReasoningEffort: "  high  "}); err != nil {
		t.Fatalf("handleAppThreadReasoningEffortSet: %v", err)
	}
	if !called {
		t.Fatal("reasoning-effort func was not called")
	}
	if got != "high" {
		t.Fatalf("func got %q, want trimmed %q", got, "high")
	}
}

func TestHandleAppThreadReasoningEffortSet_RejectsUnknownEffort(t *testing.T) {
	s := NewServer(ServerConfig{})
	called := false
	s.SetReasoningEffortFunc(func(string) error { called = true; return nil })

	if _, err := s.handleAppThreadReasoningEffortSet(context.Background(), appwire.ThreadReasoningEffortSetParams{ReasoningEffort: "hihg"}); err == nil {
		t.Fatal("expected an error for an unknown reasoning-effort value")
	}
	if called {
		t.Fatal("the setter must not be called for an invalid value")
	}
}

func TestHandleAppThreadReasoningEffortSet_NoneStaysNone(t *testing.T) {
	s := NewServer(ServerConfig{})
	var got string
	called := false
	s.SetReasoningEffortFunc(func(e string) error { got = e; called = true; return nil })

	if _, err := s.handleAppThreadReasoningEffortSet(context.Background(), appwire.ThreadReasoningEffortSetParams{ReasoningEffort: "off"}); err != nil {
		t.Fatalf("handleAppThreadReasoningEffortSet: %v", err)
	}
	if !called || got != "none" {
		t.Fatalf("off should normalize to the explicit \"none\"; called=%v got=%q", called, got)
	}
}

func TestHandleAppThreadReasoningEffortSet_UnavailableWhenFuncUnset(t *testing.T) {
	s := NewServer(ServerConfig{})
	if _, err := s.handleAppThreadReasoningEffortSet(context.Background(), appwire.ThreadReasoningEffortSetParams{ReasoningEffort: "high"}); err == nil {
		t.Fatal("expected an unavailable error when the reasoning-effort func is unset")
	}
}

func TestServerAppWireReasoningEffortSet(t *testing.T) {
	for _, tc := range []struct {
		name          string
		effort        string
		installHook   bool
		wantErr       bool
		wantCalled    bool
		wantEffortGot string
	}{
		{name: "trimmed value reaches the hook", effort: "  high  ", installHook: true, wantCalled: true, wantEffortGot: "high"},
		{name: "unknown effort is rejected before the hook", effort: "hihg", installHook: true, wantErr: true},
		{name: "off normalizes to none", effort: "off", installHook: true, wantCalled: true, wantEffortGot: "none"},
		{name: "unwired func is unavailable", effort: "high", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(ServerConfig{})
			var got string
			called := false
			if tc.installHook {
				s.SetReasoningEffortFunc(func(e string) error { got = e; called = true; return nil })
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
