package diagfixture

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/internal/acpdiag"
)

const recordedJSON = `{
	"id": "fixture",
	"time": "2026-12-19T10:11:12Z",
	"launcher": "session",
	"working_dir": "/work/marker-7d1",
	"class": "harness_error",
	"next_step": "next-step-fixture",
	"step": "initialize",
	"elapsed_ms": 1234,
	"exit": {"code": 3, "signal": "killed", "by_evener": true, "confirmed": true},
	"resolution": {
		"source": "path",
		"registry_path": "/registry/acp-harnesses.toml",
		"connector": "connector-fixture",
		"connector_version": "1.2.3",
		"agent": "agent-fixture",
		"agent_path": "/bin/agent-fixture",
		"command": "/cmd/agent-fixture",
		"agent_real_path": "/real/agent-fixture",
		"node": "/bin/node",
		"missing": {"program": "node", "install": "install-fixture"},
		"launch_blocked": true,
		"shadowed": [{"program": "agent-fixture", "path": "/other/agent-fixture", "state": "shadowed"}],
		"registry_error": "REGISTRY-ERROR-MARKER-7d1"
	},
	"initialize_name": "init-name-fixture",
	"initialize_version": "init-version-fixture",
	"agent_version": "agent-version-fixture",
	"path": "/marker-7d1/bin",
	"account": "ACCOUNT-MARKER-7d1",
	"declared_env": [{"name": "ENV_FIXTURE", "set": true}],
	"peer": {"code": -32000, "message": "PEER-MARKER-7d1", "data": {"detail": "peer-data-fixture"}},
	"stderr": "STDERR-MARKER-7d1\n",
	"error": "ERROR-MARKER-7d1"
}`

// Markers are the detail-tier values a summary must never carry.
var Markers = []string{"STDERR-MARKER-7d1", "PEER-MARKER-7d1", "ERROR-MARKER-7d1", "ACCOUNT-MARKER-7d1", "/marker-7d1/bin", "REGISTRY-ERROR-MARKER-7d1"}

// Recorded returns a diagnostic with every field set, decoded from
// the record format so tests name no type behind Exit or Peer.
func Recorded(t *testing.T, id string) acpdiag.Diagnostic {
	t.Helper()
	var d acpdiag.Diagnostic
	if err := json.Unmarshal([]byte(recordedJSON), &d); err != nil {
		t.Fatal(err)
	}
	d.ID = id
	return d
}
