package appwire

// Protocol-shape tests for evener/host/operations (deploy pipeline 08b §8,
// §10): the catalog pins the method's params and response types, the params and
// response marshal field-for-field with the §10 presence rule —
// generation/incarnationId exactly on host-pinned reads — and OperationRecord
// carries incarnationId.

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestHostOperationsParamsMarshalFieldForField pins §10's params: every field
// optional (empty params list the first unfiltered page) and lowerCamel on the
// wire.
func TestHostOperationsParamsMarshalFieldForField(t *testing.T) {
	assertJSONKeys(t, HostOperationsParams{})

	assertJSONKeys(t, HostOperationsParams{
		Name:          "m4",
		OperationID:   "op-1",
		State:         OperationStateRunning,
		Generation:    2,
		IncarnationID: "inc-m4",
		ID:            "00000000000000000007",
		Limit:         50,
	}, "name", "operationId", "state", "generation", "incarnationId", "id", "limit")
}

// TestHostOperationsResponsePresenceRules pins §10's response shape: the
// operations list always present, and generation/incarnationId present exactly
// on host-pinned reads.
func TestHostOperationsResponsePresenceRules(t *testing.T) {
	pinned := HostOperationsResponse{
		Operations:    []OperationRecord{},
		Generation:    2,
		IncarnationID: "inc-m4",
	}
	assertJSONKeys(t, pinned, "operations", "generation", "incarnationId")

	unfiltered := HostOperationsResponse{Operations: []OperationRecord{}}
	assertJSONKeys(t, unfiltered, "operations")

	empty := HostOperationsResponse{Operations: []OperationRecord{}}
	assertJSONKeys(t, empty, "operations")
}

// TestOperationRecordCarriesTheOperationsFields pins §10's OperationRecord
// field-for-field: every servable field is present, and S6's `compacted`
// marker appears exactly on a tombstone replay (fencing-owned
// orphanBoundary/orphanResolved/attestation stay off it until their slices,
// per the type's own comment).
func TestOperationRecordCarriesTheOperationsFields(t *testing.T) {
	record := OperationRecord{
		ID:                "00000000000000000007",
		ClientOperationID: "op-1",
		Host:              "m4",
		Generation:        2,
		IncarnationID:     "inc-m4",
		Kind:              "deploy",
		State:             OperationStateComplete,
		Progress:          []OperationProgressEntry{{TS: "2026-09-28T00:00:00Z", Message: "done"}},
		Result:            &OperationResult{OK: true, Message: "deployed"},
		CreatedAt:         "2026-09-28T00:00:00Z",
		UpdatedAt:         "2026-09-28T00:01:00Z",
		HostRemoved:       false,
	}
	assertJSONKeys(t, record, "id", "clientOperationId", "host", "generation", "incarnationId",
		"kind", "state", "progress", "result", "createdAt", "updatedAt", "hostRemoved")
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"incarnationId":"inc-m4"`) {
		t.Fatalf("record bytes %s carry no incarnationId", raw)
	}
	record.Compacted = true
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal(compacted): %v", err)
	}
	if !strings.Contains(string(raw), `"compacted":true`) {
		t.Fatalf("tombstone-replay record bytes %s carry no compacted marker", raw)
	}
	record.Compacted = false
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal(retained): %v", err)
	}
	if strings.Contains(string(raw), `"compacted"`) {
		t.Fatalf("retained record bytes %s carry a compacted marker", raw)
	}
}

// TestHostOperationsWireShapes pins §10's params and response shapes with
// their values: every filter is optional, the params carry their lowerCamel
// value column including the read limit, the operations list is always
// present, and generation/incarnationId appear exactly on host-pinned reads.
func TestHostOperationsWireShapes(t *testing.T) {
	t.Run("params empty", func(t *testing.T) {
		assertJSONKeys(t, HostOperationsParams{})
	})
	t.Run("params fields", func(t *testing.T) {
		params := HostOperationsParams{
			Name:          "m4",
			OperationID:   "op-1",
			State:         OperationStateRunning,
			Generation:    2,
			IncarnationID: "inc-m4",
			ID:            "00000000000000000007",
			Limit:         50,
		}
		assertJSONKeys(t, params, "name", "operationId", "state", "generation", "incarnationId", "id", "limit")
		assertJSONValues(t, params, map[string]string{
			"name":          `"m4"`,
			"operationId":   `"op-1"`,
			"state":         `"running"`,
			"generation":    `2`,
			"incarnationId": `"inc-m4"`,
			"id":            `"00000000000000000007"`,
			"limit":         `50`,
		})
	})
	t.Run("response pinned", func(t *testing.T) {
		pinned := HostOperationsResponse{
			Operations:    []OperationRecord{},
			Generation:    2,
			IncarnationID: "inc-m4",
		}
		assertJSONKeys(t, pinned, "operations", "generation", "incarnationId")
		assertJSONValues(t, pinned, map[string]string{
			"operations":    `[]`,
			"generation":    `2`,
			"incarnationId": `"inc-m4"`,
		})
	})
	t.Run("response unfiltered", func(t *testing.T) {
		unfiltered := HostOperationsResponse{Operations: []OperationRecord{}}
		assertJSONKeys(t, unfiltered, "operations")
		assertJSONValues(t, unfiltered, map[string]string{"operations": `[]`})
	})
}

// TestOperationRecordWireShape pins §10's OperationRecord field-for-field:
// every servable field is present with its value, the closed state set names
// its wire strings, and S6's compacted marker appears exactly on a tombstone
// replay (fencing-owned orphanBoundary/orphanResolved/attestation stay off it
// until their slices, per the type's own comment).
func TestOperationRecordWireShape(t *testing.T) {
	record := OperationRecord{
		ID:                "00000000000000000007",
		ClientOperationID: "op-1",
		Host:              "m4",
		Generation:        2,
		IncarnationID:     "inc-m4",
		Kind:              "deploy",
		State:             OperationStateComplete,
		Progress:          []OperationProgressEntry{{TS: "2026-09-28T00:00:00Z", Message: "done"}},
		Result:            &OperationResult{OK: true, Message: "deployed"},
		CreatedAt:         "2026-09-28T00:00:00Z",
		UpdatedAt:         "2026-09-28T00:01:00Z",
		HostRemoved:       false,
	}
	t.Run("fields", func(t *testing.T) {
		assertJSONKeys(t, record, "id", "clientOperationId", "host", "generation", "incarnationId",
			"kind", "state", "progress", "result", "createdAt", "updatedAt", "hostRemoved")
		assertJSONValues(t, record, map[string]string{
			"id":                `"00000000000000000007"`,
			"clientOperationId": `"op-1"`,
			"host":              `"m4"`,
			"generation":        `2`,
			"incarnationId":     `"inc-m4"`,
			"kind":              `"deploy"`,
			"state":             `"complete"`,
			"progress":          `[{"ts":"2026-09-28T00:00:00Z","message":"done"}]`,
			"result":            `{"ok":true,"message":"deployed"}`,
			"createdAt":         `"2026-09-28T00:00:00Z"`,
			"updatedAt":         `"2026-09-28T00:01:00Z"`,
			"hostRemoved":       `false`,
		})
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(raw), `"incarnationId":"inc-m4"`) {
			t.Fatalf("record bytes %s carry no incarnationId", raw)
		}
	})
	t.Run("compacted tombstone", func(t *testing.T) {
		tombstone := record
		tombstone.Compacted = true
		raw, err := json.Marshal(tombstone)
		if err != nil {
			t.Fatalf("marshal(compacted): %v", err)
		}
		if !strings.Contains(string(raw), `"compacted":true`) {
			t.Fatalf("tombstone-replay record bytes %s carry no compacted marker", raw)
		}
	})
	t.Run("retained record", func(t *testing.T) {
		raw, err := json.Marshal(record)
		if err != nil {
			t.Fatalf("marshal(retained): %v", err)
		}
		if strings.Contains(string(raw), `"compacted"`) {
			t.Fatalf("retained record bytes %s carry a compacted marker", raw)
		}
	})
	t.Run("states", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			state OperationState
			wire  string
		}{
			{"pending", OperationStatePending, "pending"},
			{"running", OperationStateRunning, "running"},
			{"complete", OperationStateComplete, "complete"},
			{"failed", OperationStateFailed, "failed"},
			{"interrupted", OperationStateInterrupted, "interrupted"},
			{"orphan-unverified", OperationStateOrphanUnverified, "orphan-unverified"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if string(tc.state) != tc.wire {
					t.Fatalf("state = %q, want %q", tc.state, tc.wire)
				}
			})
		}
	})
}

func TestOperationRecordProvisionReportJSON(t *testing.T) {
	// Deploy record omits "provision" key completely (absent-when-unknown).
	deploy := OperationRecord{ID: "00000000000000000001", ClientOperationID: "c1", Host: "m4", Kind: "deploy", State: OperationStateComplete}
	raw, err := json.Marshal(deploy)
	if err != nil {
		t.Fatalf("marshal deploy: %v", err)
	}
	if strings.Contains(string(raw), `"provision"`) {
		t.Fatalf("deploy record must omit provision key, got %s", raw)
	}
	// Provision record round-trips aggregate counts, items, and itemsTruncated.
	prov := OperationRecord{
		ID: "00000000000000000002", ClientOperationID: "c2", Host: "m4", Kind: "provision", State: OperationStateComplete,
		Provision: &ProvisionReport{
			Added: 2, Updated: 1, Skipped: 1, ActionNeeded: 1, ItemsTruncated: true,
			Items: []ProvisionItemResult{{ID: "cred:oai-jrv", Category: ProvisionCategoryCredentials, Label: "oai-jrv", Action: ProvisionResultActionNeeded, InstanceName: "oai-jrv"}},
		},
	}
	raw, err = json.Marshal(prov)
	if err != nil {
		t.Fatalf("marshal provision: %v", err)
	}
	var got OperationRecord
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal provision: %v", err)
	}
	if got.Provision == nil || got.Provision.Added != 2 || got.Provision.ActionNeeded != 1 || !got.Provision.ItemsTruncated || len(got.Provision.Items) != 1 || got.Provision.Items[0].InstanceName != "oai-jrv" {
		t.Fatalf("round-trip mismatch: %+v", got.Provision)
	}
}

// TestProvisionVocabularyPinsTheWireValues pins the closed provision
// vocabularies to their wire strings, and checks the two validated enums
// reject values this build does not know.
func TestProvisionVocabularyPinsTheWireValues(t *testing.T) {
	categories := map[ProvisionCategory]string{
		ProvisionCategoryProviders:      "providers",
		ProvisionCategoryCredentials:    "credentials",
		ProvisionCategoryPlugins:        "plugins",
		ProvisionCategoryAgentsDoc:      "agentsDoc",
		ProvisionCategoryLaunchDefaults: "launchDefaults",
		ProvisionCategoryUserFiles:      "userFiles",
	}
	for category, wire := range categories {
		if string(category) != wire {
			t.Errorf("category %q carries wire value %q", category, wire)
		}
		if !category.Valid() {
			t.Errorf("%q is not a valid provision category", category)
		}
	}
	if ProvisionCategory("bogus").Valid() {
		t.Error("bogus provision category accepted")
	}
	resultActions := map[ProvisionResultAction]string{
		ProvisionResultAdded:        "added",
		ProvisionResultUpdated:      "updated",
		ProvisionResultUnchanged:    "unchanged",
		ProvisionResultSkipped:      "skipped",
		ProvisionResultFailed:       "failed",
		ProvisionResultActionNeeded: "action-needed",
	}
	for action, wire := range resultActions {
		if string(action) != wire {
			t.Errorf("result action %q carries wire value %q", action, wire)
		}
		if !action.Valid() {
			t.Errorf("%q is not a valid provision result action", action)
		}
	}
	if ProvisionResultAction("bogus").Valid() {
		t.Error("bogus provision result action accepted")
	}
}

// assertJSONValues checks that v marshals to a JSON object whose keys are
// exactly want's keys and whose raw JSON values equal want's value column.
func assertJSONValues(t *testing.T, v any, want map[string]string) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("marshal %T produced non-object %s: %v", v, raw, err)
	}
	if len(object) != len(want) {
		t.Fatalf("fields of %s = %v, want %v", raw, objectKeys(object), want)
	}
	for key, wantValue := range want {
		value, ok := object[key]
		if !ok {
			t.Fatalf("fields of %s = %v, want key %q", raw, objectKeys(object), key)
		}
		if string(value) != wantValue {
			t.Fatalf("field %q of %s = %s, want %s", key, raw, value, wantValue)
		}
	}
}
