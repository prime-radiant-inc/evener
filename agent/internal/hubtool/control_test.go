package hubtool

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestManagerOperationResult(t *testing.T) {
	t.Parallel()
	response := appwire.SessionOperationResponse{Control: &appwire.SessionControlResponse{}}
	if result, err := OperationResult(response, nil); err != nil || !reflect.DeepEqual(result, response) {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	refusal := errors.New("refusal")
	if result, err := OperationResult(response, refusal); result != nil || !errors.Is(err, refusal) {
		t.Fatalf("refused result = %+v, err = %v", result, err)
	}
}

func TestManagerControlSchemaHasEveryBehaviorAction(t *testing.T) {
	t.Parallel()
	want := []string{"approval", "resume", "fork", "clear", "model", "vision_model", "reasoning_effort", "compact", "drain_queue", "promote_queued", "cancel_queued", "rename", "goal", "human_notes", "remove_url", "archive", "delete", "pin", "unpin", "seen"}
	schema := managerControlSchema()
	props := schema["properties"].(map[string]any)
	got := props["action"].(map[string]any)["enum"]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("advertised actions=%v, behavior cases=%v", got, want)
	}
	for _, name := range want {
		t.Run(name, func(t *testing.T) {
			var params any
			for _, action := range managerControlActions {
				if action.name == name {
					params = action.params
					break
				}
			}
			if params == nil {
				t.Fatalf("%s has no typed wire action", name)
			}
			raw, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			if _, hasRef := fields["ref"]; hasRef || name == "resume" {
				fields["ref"] = "local:worker"
			}
			if name == "archive" {
				fields["kind"] = "session"
			}
			raw, err = json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			request, err := decodeManagerControl(name, raw)
			if err != nil {
				t.Fatalf("schema-advertised action has no typed dispatch: %v", err)
			}
			if request.Action != name {
				t.Fatalf("wrong action: %+v", request)
			}
		})
	}
	for _, raw := range []string{
		`{"action":"approval","approval":{"ref":"local:worker","escalationId":"esc"},"resume":{"ref":"local:worker"}}`,
		`{"action":"approval","resume":{"ref":"local:worker"}}`,
		`{"action":"unknown","approval":{"ref":"local:worker"}}`,
	} {
		var request appwire.SessionControlRequest
		if err := json.Unmarshal([]byte(raw), &request); err == nil {
			t.Fatalf("closed union accepted %s", raw)
		}
	}
	for _, tc := range []struct {
		name    string
		request appwire.SessionControlRequest
	}{
		{"approval", appwire.SessionControlRequest{Action: "approval", Approval: &appwire.SandboxEscalationResolveParams{ManagerProof: &appwire.SessionActorProof{}}}},
		{"drain_queue", appwire.SessionControlRequest{Action: "drain_queue", DrainQueue: &appwire.TurnDrainAsSteerParams{ManagerProof: &appwire.SessionActorProof{}}}},
		{"promote_queued", appwire.SessionControlRequest{Action: "promote_queued", PromoteQueued: &appwire.TurnPromoteQueuedAsSteerParams{ManagerProof: &appwire.SessionActorProof{}}}},
	} {
		if err := (appwire.SessionOperationRequest{Control: &tc.request}).Validate(); err == nil {
			t.Fatalf("external %s operation accepted forged actor proof", tc.name)
		}
		if _, err := decodeManagerControl(tc.name, []byte(`{"ref":"local:worker","managerProof":{"actor":{"kind":"manager"}}}`)); err == nil {
			t.Fatalf("%s tool forged actor proof", tc.name)
		}
	}
	if _, err := decodeManagerControl("approval", []byte(`{"ref":"local:worker","threadId":"other"}`)); err == nil {
		t.Fatal("tool supplied bare thread alias")
	}
	if _, err := decodeManagerControl("archive", []byte(`{"kind":"project","id":"other","archived":true}`)); err == nil {
		t.Fatal("project archive escaped session-only authority")
	}
}

// TestManagerDeleteSchemaStaysRefOnly pins that Manager's session_control
// delete cannot expand to an ACP tree: the tool advertises no includeChildren
// argument, and the closed schema rejects one.
func TestManagerDeleteSchemaStaysRefOnly(t *testing.T) {
	t.Parallel()
	branches, ok := managerControlSchema()["oneOf"].([]any)
	if !ok {
		t.Fatal("Manager control schema has no action union")
	}
	for _, branch := range branches {
		properties, ok := branch.(map[string]any)["properties"].(map[string]any)
		if !ok {
			continue
		}
		if properties["action"].(map[string]any)["const"] != "delete" {
			continue
		}
		arguments := properties["arguments"].(map[string]any)
		fields := arguments["properties"].(map[string]any)
		if _, advertised := fields["includeChildren"]; advertised {
			t.Fatal("Manager delete advertises tree expansion")
		}
		if required, _ := arguments["required"].([]string); !reflect.DeepEqual(required, []string{"ref"}) {
			t.Fatalf("Manager delete required fields = %v, want ref only", required)
		}
		return
	}
	t.Fatal("Manager control schema has no delete branch")
}

func TestManagerStopModesTypedScopes(t *testing.T) {
	t.Parallel()
	base := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"job_id": map[string]any{"type": "string"}, "include_children": map[string]any{"type": "boolean"}}, "required": []string{"job_id"}}
	schema := StopSchema(base)
	props := schema["properties"].(map[string]any)
	if _, ordinary := props["job_id"]; !ordinary {
		t.Fatal("ordinary recursive job_stop job_id disappeared")
	}
	branches := props["hub"].(map[string]any)["oneOf"].([]any)
	if len(branches) != 6 {
		t.Fatalf("human stop branches=%d, want interrupt, delegate, owned_delegate, job, shutdown, force_stop", len(branches))
	}
	if _, ordinaryRequired := schema["required"]; ordinaryRequired {
		t.Fatal("ordinary target incorrectly required for Manager mode")
	}
	for _, tc := range []struct {
		arguments map[string]any
		wire      appwire.SessionStopRequest
	}{
		{
			map[string]any{"ref": "local:worker", "clientMutationId": "id"},
			appwire.SessionStopRequest{Mode: "interrupt", Interrupt: &appwire.TurnInterruptParams{Ref: "local:worker", ClientMutationID: "id"}},
		},
		{
			map[string]any{"ref": "local:worker", "delegateId": "dlg_1"},
			appwire.SessionStopRequest{Mode: "delegate", Delegate: &appwire.DelegateStopParams{Ref: "local:worker", DelegateID: "dlg_1"}},
		},
		{
			map[string]any{"ref": "local:worker", "delegateId": "dlg_1"},
			appwire.SessionStopRequest{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{Ref: "local:worker", DelegateID: "dlg_1"}},
		},
		{
			map[string]any{"ref": "local:worker", "jobId": "job_1", "includeChildren": true, "maxWaitMs": 1},
			appwire.SessionStopRequest{Mode: "job", Job: &appwire.SessionJobStopParams{Ref: "local:worker", JobID: "job_1", IncludeChildren: true, MaxWaitMS: 1}},
		},
		{
			map[string]any{"ref": "local:worker"},
			appwire.SessionStopRequest{Mode: "shutdown", Shutdown: &appwire.ThreadShutdownParams{Ref: "local:worker"}},
		},
		{
			map[string]any{"ref": "local:worker"},
			appwire.SessionStopRequest{Mode: "force_stop", ForceStop: &appwire.ThreadForceStopParams{Ref: "local:worker"}},
		},
	} {
		t.Run(tc.wire.Mode, func(t *testing.T) {
			request, err := DecodeStop(map[string]any{
				"hub":    map[string]any{"mode": tc.wire.Mode, "arguments": tc.arguments},
				"intent": "Stopping a worker",
			})
			if err != nil || !reflect.DeepEqual(request, tc.wire) {
				t.Fatalf("decoded stop=%+v err=%v, want %+v", request, err, tc.wire)
			}
			raw, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			var decoded appwire.SessionStopRequest
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded, tc.wire) {
				t.Fatalf("stop mode changed payload: got %+v want %+v", decoded, tc.wire)
			}
			mismatched := tc.wire
			mismatched.Mode = "other"
			if err := mismatched.Validate(); err == nil {
				t.Fatal("mismatched stop payload accepted")
			}
		})
	}
	for _, raw := range []string{
		`{"job_id":"job_1","hub":{"mode":"shutdown","arguments":{"ref":"local:worker"}}}`,
		`{"hub":{"mode":"shutdown","extra":true,"arguments":{"ref":"local:worker"}}}`,
		`{"hub":{"mode":"shutdown","arguments":null}}`,
		`{"hub":{"mode":"other","arguments":{"ref":"local:worker"}}}`,
		`{"hub":{"mode":"delegate","arguments":{"ref":"local:worker","threadId":"other","delegateId":"dlg_1"}}}`,
		`{"hub":{"mode":"force_stop","arguments":{"ref":"worker"}}}`,
		`{"hub":{"mode":"job","arguments":{"ref":"local:worker","jobId":"job_1","delegateId":"dlg_1"}}}`,
		`{"hub":{"mode":"job","arguments":{"ref":"local:worker","jobId":"dlg_wrong"}}}`,
		`{"hub":{"mode":"owned_delegate","arguments":{"ref":"local:worker","delegateId":"dlg_1","maxWaitMs":-1}}}`,
	} {
		var args map[string]any
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		var wire appwire.WireError
		if _, err := DecodeStop(args); !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Fatalf("stop %s: got %v, want InvalidParams", raw, err)
		}
	}
	if err := (appwire.SessionStopRequest{Mode: "interrupt", Interrupt: &appwire.TurnInterruptParams{}, Delegate: &appwire.DelegateStopParams{}}).Validate(); err == nil {
		t.Fatal("multiple stop payloads accepted")
	}
	for _, request := range []appwire.SessionStopRequest{
		{Mode: "job", Job: &appwire.SessionJobStopParams{JobID: "dlg_wrong"}},
		{Mode: "job", Job: &appwire.SessionJobStopParams{JobID: "job_valid", MaxWaitMS: -1}},
		{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{DelegateID: "job_wrong"}},
		{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{DelegateID: "dlg_valid", MaxWaitMS: -1}},
		{Mode: "delegate", Delegate: &appwire.DelegateStopParams{DelegateID: "job_wrong"}},
		{Mode: "delegate", Delegate: &appwire.DelegateStopParams{DelegateID: "dlg_ok"}, Job: &appwire.SessionJobStopParams{JobID: "job_smuggled"}},
	} {
		if err := request.Validate(); err == nil {
			t.Fatalf("accepted wrong-prefix or smuggled payload: %+v", request)
		}
	}
}

// WithStrictOff pins the composed adapters' contract: the Manager schema's
// optional and mutually exclusive branches must not be strictified.
func TestWithStrictOff(t *testing.T) {
	t.Parallel()
	def := WithStrictOff(llm.ToolDefinition{Name: "hub_branch_tool", Parameters: map[string]any{"type": "object"}})
	if def.Name != "hub_branch_tool" {
		t.Fatalf("WithStrictOff lost the definition: %+v", def)
	}
	if def.Strict == nil || *def.Strict {
		t.Fatal("composed definition must carry an explicit non-strict flag")
	}
}
