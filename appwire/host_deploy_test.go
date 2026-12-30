package appwire

// Protocol-shape tests for the deploy pipeline's deploy/restart wire shapes
// (08b §10).

import (
	"testing"
)

// TestHostDeployAndRestartRequestShapes pins §10's request and response fields
// field-for-field.
func TestHostDeployAndRestartRequestShapes(t *testing.T) {
	assertJSONKeys(t, HostDeployParams{Name: "m4", Token: "t", OperationID: "op-1"}, "name", "token", "operationId")
	assertJSONKeys(t, HostDeployResponse{ID: "1", ClientOperationID: "op-1", State: OperationStatePending},
		"id", "clientOperationId", "state")
	assertJSONKeys(t, HostRestartParams{Name: "m4", OperationID: "op-1", Generation: 2, IncarnationID: "inc-2"},
		"name", "operationId", "generation", "incarnationId")
	assertJSONKeys(t, HostRestartResponse{ID: "1", ClientOperationID: "op-1", State: OperationStatePending},
		"id", "clientOperationId", "state")
}
