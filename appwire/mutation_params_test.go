package appwire

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestValidateMutationParamsRequiredFieldsPerMethod(t *testing.T) {
	identity := []string{"clientMutationId", "expectedInstanceId"}
	with := func(extra ...string) []string { return append(append([]string{}, identity...), extra...) }
	table := map[string][]string{
		MethodTurnStart:                identity,
		MethodTurnSteer:                identity,
		MethodTurnInterrupt:            identity,
		MethodTurnQueue:                identity,
		MethodTurnDrainAsSteer:         with("expectedQueueRevision"),
		MethodTurnPromoteQueuedAsSteer: with("expectedEntryId"),
		MethodTurnCancelQueued:         with("expectedEntryId"),
		MethodThreadClear:              identity,
		MethodNotesHumanSet:            identity,
		MethodUrlsRemove:               identity,
	}
	payload := func(fields []string, omit string) json.RawMessage {
		obj := map[string]any{}
		for _, f := range fields {
			if f == omit {
				continue
			}
			if f == "expectedQueueRevision" {
				obj[f] = 3
			} else {
				obj[f] = "value"
			}
		}
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for method, fields := range table {
		if err := ValidateMutationParams(method, payload(fields, "")); err != nil {
			t.Errorf("%s with every field: %v", method, err)
		}
		for _, omitted := range fields {
			err := ValidateMutationParams(method, payload(fields, omitted))
			if omitted == "expectedQueueRevision" {
				if err == nil {
					t.Errorf("%s without %s accepted", method, omitted)
				}
				continue
			}
			missing, ok := errors.AsType[MissingMutationFieldError](err)
			if !ok || missing.Field != omitted {
				t.Errorf("%s without %s: got %v", method, omitted, err)
			}
		}
	}
}

func TestValidateMutationParamsIgnoresUnlistedMethods(t *testing.T) {
	if err := ValidateMutationParams(MethodThreadList, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("unlisted method: %v", err)
	}
}

// TestValidateMutationParams pins which mutation methods require the retry-safe
// identity and precondition fields, the accepted parameter shapes, and the
// rejection of missing, empty, malformed or mistyped values.
func TestValidateMutationParams(t *testing.T) {
	identity := []string{"clientMutationId", "expectedInstanceId"}
	with := func(extra ...string) []string { return append(append([]string{}, identity...), extra...) }
	requiredFields := []struct {
		method string
		fields []string
	}{
		{MethodTurnStart, identity},
		{MethodTurnSteer, identity},
		{MethodTurnInterrupt, identity},
		{MethodTurnQueue, identity},
		{MethodTurnDrainAsSteer, with("expectedQueueRevision")},
		{MethodTurnPromoteQueuedAsSteer, with("expectedEntryId")},
		{MethodTurnCancelQueued, with("expectedEntryId")},
		{MethodThreadClear, identity},
		{MethodNotesHumanSet, identity},
		{MethodUrlsRemove, identity},
	}
	payload := func(fields []string, omit string) json.RawMessage {
		obj := map[string]any{}
		for _, f := range fields {
			if f == omit {
				continue
			}
			if f == "expectedQueueRevision" {
				obj[f] = 3
			} else {
				obj[f] = "value"
			}
		}
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, tc := range requiredFields {
		t.Run(tc.method, func(t *testing.T) {
			if err := ValidateMutationParams(tc.method, payload(tc.fields, "")); err != nil {
				t.Errorf("%s with every field: %v", tc.method, err)
			}
			for _, omitted := range tc.fields {
				err := ValidateMutationParams(tc.method, payload(tc.fields, omitted))
				if omitted == "expectedQueueRevision" {
					if err == nil {
						t.Errorf("%s without %s accepted", tc.method, omitted)
					}
					continue
				}
				missing, ok := errors.AsType[MissingMutationFieldError](err)
				if !ok || missing.Field != omitted {
					t.Errorf("%s without %s: got %v", tc.method, omitted, err)
				}
			}
		})
	}

	tests := []struct {
		name        string
		method      string
		params      string
		wantErr     bool
		wantMissing string
	}{
		{name: "turn/start", method: MethodTurnStart, params: `{"clientMutationId":"m1","expectedInstanceId":"i1"}`},
		{name: "turn/steer", method: MethodTurnSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1"}`},
		{name: "turn/interrupt", method: MethodTurnInterrupt, params: `{"clientMutationId":"m1","expectedInstanceId":"i1"}`},
		{name: "turn/queue", method: MethodTurnQueue, params: `{"clientMutationId":"m1","expectedInstanceId":"i1"}`},
		{name: "turn/drain as steer revision zero", method: MethodTurnDrainAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedQueueRevision":0}`},
		{name: "turn/drain as steer revision three", method: MethodTurnDrainAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedQueueRevision":3}`},
		{name: "turn/promote queued as steer entry q1", method: MethodTurnPromoteQueuedAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedEntryId":"q1"}`},
		{name: "turn/promote queued as steer entry qe_1", method: MethodTurnPromoteQueuedAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedEntryId":"qe_1"}`},
		{name: "turn/cancel queued entry q1", method: MethodTurnCancelQueued, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedEntryId":"q1"}`},
		{name: "turn/start empty shape", method: MethodTurnStart, params: `{}`, wantErr: true},
		{name: "turn/steer empty shape", method: MethodTurnSteer, params: `{}`, wantErr: true},
		{name: "turn/interrupt empty shape", method: MethodTurnInterrupt, params: `{}`, wantErr: true},
		{name: "turn/queue empty shape", method: MethodTurnQueue, params: `{}`, wantErr: true},
		{name: "turn/drain as steer empty shape", method: MethodTurnDrainAsSteer, params: `{}`, wantErr: true},
		{name: "turn/promote queued as steer empty shape", method: MethodTurnPromoteQueuedAsSteer, params: `{}`, wantErr: true},
		{name: "turn/cancel queued empty shape", method: MethodTurnCancelQueued, params: `{}`, wantErr: true},
		{name: "turn/drain as steer without queue revision", method: MethodTurnDrainAsSteer, params: `{"clientMutationId":"m1"}`, wantErr: true},
		{name: "turn/promote queued as steer without entry", method: MethodTurnPromoteQueuedAsSteer, params: `{"clientMutationId":"m1"}`, wantErr: true},
		{name: "turn/drain as steer revision null", method: MethodTurnDrainAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedQueueRevision":null}`, wantErr: true},
		{name: "turn/drain as steer revision fractional", method: MethodTurnDrainAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedQueueRevision":1.5}`, wantErr: true},
		{name: "turn/drain as steer revision negative", method: MethodTurnDrainAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedQueueRevision":-1}`, wantErr: true},
		{name: "turn/drain as steer revision string", method: MethodTurnDrainAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedQueueRevision":"0"}`, wantErr: true},
		{name: "turn/drain as steer revision overflow", method: MethodTurnDrainAsSteer, params: `{"clientMutationId":"m1","expectedInstanceId":"i1","expectedQueueRevision":18446744073709551616}`, wantErr: true},
		{name: "invalid JSON", method: MethodTurnStart, params: `not-json`, wantErr: true},
		{name: "whitespace clientMutationId", method: MethodTurnStart, params: `{"clientMutationId":"  "}`, wantMissing: "clientMutationId"},
		{name: "non-string clientMutationId", method: MethodTurnStart, params: `{"clientMutationId":123}`, wantMissing: "clientMutationId"},
		{name: "unlisted method", method: MethodThreadList, params: `{}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateMutationParams(tc.method, json.RawMessage(tc.params))
			if tc.wantMissing != "" {
				missing, ok := errors.AsType[MissingMutationFieldError](err)
				if !ok || missing.Field != tc.wantMissing {
					t.Errorf("%s: got %v, want missing %s", tc.method, err, tc.wantMissing)
				}
				return
			}
			if tc.wantErr {
				if err == nil {
					t.Fatal("invalid mutation shape accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("valid mutation shape rejected: %v", err)
			}
		})
	}
}
