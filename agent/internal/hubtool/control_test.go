package hubtool

import (
	"encoding/json"
	"reflect"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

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
