package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

// A Clear replaces the session behind a ref that stays the same. Every action a
// person takes on the ref afterwards reaches the replacement, also when the
// session's daemon runs behind another hub.
func TestActionsReachClearedSessionOnRemoteHost(t *testing.T) {
	const (
		ref     = "local:before"
		farRef  = "far:before"
		current = "after"
	)
	text := []appwire.InputItem{{Type: "text", Text: "carry on"}}
	skill := []appwire.InputItem{{Type: "skill", Name: "review"}}
	for name, tc := range map[string]struct {
		method string
		params any
	}{
		"start":            {appwire.MethodTurnStart, appwire.TurnStartParams{Ref: farRef, ClientMutationID: "m1", ExpectedInstanceID: current, Input: text}},
		"steer":            {appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: farRef, ClientMutationID: "m1", ExpectedInstanceID: current, Input: text}},
		"steer with skill": {appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: farRef, ClientMutationID: "m1", ExpectedInstanceID: current, Input: skill}},
		"interrupt":        {appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{Ref: farRef, ClientMutationID: "m1", ExpectedInstanceID: current}},
		"approve":          {appwire.MethodEvenerSandboxEscalationResolve, appwire.SandboxEscalationResolveParams{Ref: farRef, EscalationID: "esc_1", Approve: true}},
		"stop delegate":    {appwire.MethodEvenerDelegateStop, appwire.DelegateStopParams{Ref: farRef, DelegateID: "dlg_1"}},
	} {
		t.Run(name, func(t *testing.T) {
			reached := make(chan string, 1)
			receipt := func(method, id string) appwire.MutationReceipt {
				reached <- method
				return appwire.MutationReceipt{ClientMutationID: id, ThreadID: current, InstanceID: current, TurnID: "turn_1"}
			}
			daemon := server.NewServer(server.ServerConfig{})
			for _, id := range []string{"before", current} {
				identity, err := server.PrepareAppIdentityForRef("local", id, ref, "")
				if err != nil {
					t.Fatal(err)
				}
				daemon.ReplaceAppIdentity(identity, nil)
			}
			daemon.SetRetrySafeTurnFunctions(server.RetrySafeTurnFunctions{
				Start: func(p appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
					return appwire.TurnStartResponse{Receipt: receipt(appwire.MethodTurnStart, p.ClientMutationID)}, nil
				},
				Steer: func(p appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
					return appwire.TurnSteerResponse{Receipt: receipt(appwire.MethodTurnSteer, p.ClientMutationID)}, nil
				},
				Queue: func(appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
					return appwire.TurnQueueResponse{}, nil
				},
				Drain: func(appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
					return appwire.TurnDrainAsSteerResponse{}, nil
				},
				Interrupt: func(_ context.Context, p appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
					return appwire.TurnInterruptResponse{Receipt: receipt(appwire.MethodTurnInterrupt, p.ClientMutationID)}, nil
				},
			})
			daemon.SetSandboxEscalationResolveFunc(func(string, bool) error {
				reached <- appwire.MethodEvenerSandboxEscalationResolve
				return nil
			})
			daemon.SetDelegateStopFunc(func(string) (appwire.DelegateStopOutcome, error) {
				reached <- appwire.MethodEvenerDelegateStop
				return appwire.DelegateStopStopping, nil
			})
			upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
			t.Cleanup(upstream.Close)

			far := newWebSourceTestServer(t, appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
				return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{
					SourceID: "local", ThreadID: current, SessionID: current, WorkspaceRef: ref,
					Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion,
				}}}
			}, http.DefaultClient))
			client := dialHubRPCInitialized(t, nearHubOf(t, far))

			if err := client.Request(t.Context(), tc.method, tc.params, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-reached:
				if got != tc.method {
					t.Fatalf("daemon served %q, want %q", got, tc.method)
				}
			default:
				t.Fatal("the action was answered without reaching the session's daemon")
			}
		})
	}
}
