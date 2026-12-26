package server

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestCommandInputWiringAndCapability(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "th_318")
	conn := newAppWireTestConn(t, srv)
	input := []appwire.InputItem{{Type: "command", Name: "probe"}, {Type: "skill", Name: "probe"}}
	var received []appwire.InputItem
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Queue: func(params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
			received = params.Input
			return appwire.TurnQueueResponse{}, nil
		},
	})
	if srv.appCapabilities("idle", false).CommandInput {
		t.Fatal("partial wiring advertises command consumption on all routes")
	}
	appWireCall[appwire.TurnQueueResponse](t, conn, appwire.MethodTurnQueue, appwire.TurnQueueParams{Ref: "local:th_318", ClientMutationID: "queue-318", ExpectedInstanceID: "th_318", Input: input})
	if !reflect.DeepEqual(received, input) {
		t.Fatalf("command/skill identities changed at seam: %+v", received)
	}
	werr := appWireCallError(t, conn, appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: "local:th_318", ClientMutationID: "steer-318", ExpectedInstanceID: "th_318", Input: input[:1]})
	if werr.Code != appwire.CodeInvalidParams {
		t.Fatalf("unwired command seam accepted selection: %+v", werr)
	}
	srv.SetRetrySafeTurnFunctions(retrySafeInputNoops())
	if !srv.appCapabilities("idle", false).CommandInput {
		t.Fatal("fully wired runtime does not advertise command input")
	}
}
