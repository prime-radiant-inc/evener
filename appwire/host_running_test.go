package appwire

// evener/host/running's wire shapes (deploy pipeline 08b §10): the required
// fencing epoch on the params, the local revision/health/process-start-time
// response with the absent-when-unknown rule for the start time, and the two
// busy-class errors §5 renders for a held per-host gate. The catalog entry is
// pinned here too, so a handler or client cannot drift from the shapes.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// TestHostRunningParamsCarryTheEpochFieldForField pins §10's params: exactly
// `fencingEpoch: {bootId, opSeq}` — the generated client carries the field, so
// a well-formed call never presents a defaulted epoch.
func TestHostRunningParamsCarryTheEpochFieldForField(t *testing.T) {
	params := HostRunningParams{FencingEpoch: FencingEpoch{BootID: "boot-1", OpSeq: 7}}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"fencingEpoch":{"bootId":"boot-1","opSeq":7}}`
	if string(raw) != want {
		t.Fatalf("params = %s, want %s", raw, want)
	}
	var decoded HostRunningParams
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.FencingEpoch != params.FencingEpoch {
		t.Fatalf("decoded epoch = %+v, want %+v", decoded.FencingEpoch, params.FencingEpoch)
	}
}

// TestHostRunningResponseAbsentWhenUnknown pins the response's presence rule:
// processStartTime is present exactly when the serving hub knows it, and absent
// — never null — otherwise.
func TestHostRunningResponseAbsentWhenUnknown(t *testing.T) {
	without, err := json.Marshal(HostRunningResponse{BuildRevision: "v1.2.3", Healthy: true})
	if err != nil {
		t.Fatalf("marshal without start time: %v", err)
	}
	if strings.Contains(string(without), "processStartTime") {
		t.Fatalf("response %s carries a processStartTime the hub does not know", without)
	}
	if string(without) != `{"buildRevision":"v1.2.3","healthy":true}` {
		t.Fatalf("response = %s, want buildRevision/healthy only", without)
	}
	with, err := json.Marshal(HostRunningResponse{BuildRevision: "dev", Healthy: false, ProcessStartTime: "2026-09-27T12:00:00Z"})
	if err != nil {
		t.Fatalf("marshal with start time: %v", err)
	}
	if !strings.Contains(string(with), `"processStartTime":"2026-09-27T12:00:00Z"`) {
		t.Fatalf("response %s lost the known process start time", with)
	}
}

// TestHostRefusalsCarryDataValues pairs each §11 discriminator this slice's
// paths emit with its numeric code and the exact data object, value column
// included: the operation-held busy refusal names its operation record id and
// the transient form carries no operation reference at all.
func TestHostRefusalsCarryDataValues(t *testing.T) {
	cases := []struct {
		name   string
		err    WireError
		want   ErrorInfo
		code   int
		data   string
		dataGo any
		forbid string
	}{
		{"token-missing", TokenMissing("no row"), ErrorTokenMissing, CodeConflict, `{"evenerErrorInfo":"token-missing"}`, nil, ""},
		{"token-mismatched", TokenMismatched("wrong shape"), ErrorTokenMismatched, CodeConflict, `{"evenerErrorInfo":"token-mismatched"}`, nil, ""},
		{"token-superseded", TokenSuperseded("newer mint"), ErrorTokenSuperseded, CodeConflict, `{"evenerErrorInfo":"token-superseded"}`, nil, ""},
		{"token-expired", TokenExpired("deadline passed"), ErrorTokenExpired, CodeConflict, `{"evenerErrorInfo":"token-expired"}`, nil, ""},
		{"conflicting-operation-id", ConflictingOperationID("used up"), ErrorConflictingOperationID, CodeConflict, `{"evenerErrorInfo":"conflicting-operation-id"}`, nil, ""},
		{"conflicting-mutation-id", ConflictingMutationID("used up"), ErrorConflictingMutationID, CodeConflict, `{"evenerErrorInfo":"conflicting-mutation-id"}`, nil, ""},
		{"host-detached", HostDetached("no channel"), ErrorHostDetached, CodeUnavailable, `{"evenerErrorInfo":"host-detached"}`, nil, ""},
		{"probe-failed", ProbeFailed("m4", ProbeFailureTimedOut, "timed out"), ErrorProbeFailed, CodeUnavailable,
			`{"evenerErrorInfo":"probe-failed","host":"m4","failure":"timed-out"}`, nil, ""},
		{"remnant-open", RemnantOpen("remnant-9", "fenced"), ErrorRemnantOpen, CodeConflict,
			`{"evenerErrorInfo":"remnant-open","remnantId":"remnant-9"}`, nil, ""},
		{"host-busy-operation", HostBusyOperation("00000000000000000042", "busy"), ErrorHostBusyOperation, CodeConflict,
			`{"evenerErrorInfo":"host-busy-operation","operationId":"00000000000000000042"}`,
			HostBusyOperationErrorData{EvenerErrorInfo: ErrorHostBusyOperation, OperationID: "00000000000000000042"}, ""},
		{"host-busy-transient", HostBusyTransient("busy"), ErrorHostBusyTransient, CodeConflict,
			`{"evenerErrorInfo":"host-busy-transient"}`, ErrorData{EvenerErrorInfo: ErrorHostBusyTransient}, "operationId"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err.Code != tc.code {
				t.Fatalf("code = %d, want %d", tc.err.Code, tc.code)
			}
			if tc.dataGo != nil && !reflect.DeepEqual(tc.err.Data, tc.dataGo) {
				t.Fatalf("data = %#v, want %#v", tc.err.Data, tc.dataGo)
			}
			raw, err := json.Marshal(tc.err)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if tc.forbid != "" && strings.Contains(string(raw), tc.forbid) {
				t.Fatalf("refusal bytes %s carry %q", raw, tc.forbid)
			}
			var envelope struct {
				Data json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatalf("unmarshal refusal %s: %v", raw, err)
			}
			if len(envelope.Data) == 0 {
				t.Fatalf("refusal %s carries no data object", raw)
			}
			var gotValue, wantValue any
			if err := json.Unmarshal(envelope.Data, &gotValue); err != nil {
				t.Fatalf("data of %s is not JSON: %v", raw, err)
			}
			if err := json.Unmarshal([]byte(tc.data), &wantValue); err != nil {
				t.Fatalf("want data %s is not JSON: %v", tc.data, err)
			}
			if !reflect.DeepEqual(gotValue, wantValue) {
				t.Fatalf("data of %s = %s, want %s", raw, envelope.Data, tc.data)
			}
			info, ok := wantValue.(map[string]any)["evenerErrorInfo"].(string)
			if !ok || info != string(tc.want) {
				t.Fatalf("data of %s carries discriminator %v, want %q", raw, info, tc.want)
			}
		})
	}
}
