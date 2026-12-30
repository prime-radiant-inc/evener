package appwire

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func roundTripInstanceEntry(t *testing.T, entry InstanceEntry) string {
	t.Helper()
	in := InstanceListResponse{Instances: []InstanceEntry{entry}}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out InstanceListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("roundtrip = %+v, want %+v", out, in)
	}
	return string(raw)
}

func TestInstanceDisabledWire(t *testing.T) {
	roundTripInstanceEntry(t, InstanceEntry{
		Name: "work", ProviderID: "openai", Protocol: "openai-chat", Auth: "bearer",
		Disabled: true, BaseURLIsDefault: true, CredentialRequired: true,
	})
	params := InstanceSetDisabledParams{Name: "work", Disabled: true, OriginClientId: "tab"}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"name":"work","disabled":true,"originClientId":"tab"}`; got != want {
		t.Fatalf("params = %s, want %s", got, want)
	}
	if ProtocolVersion != "evener-appwire-v7" {
		t.Fatalf("ProtocolVersion = %q, want additive availability on v7", ProtocolVersion)
	}
}

// A disabled model stays in the inventory so the choice survives catalog refreshes.
func TestInstanceModelDisabledWire(t *testing.T) {
	got := roundTripInstanceEntry(t, InstanceEntry{
		Name: "work", ProviderID: "openai", Protocol: "openai-chat", Auth: "bearer",
		ActiveSource: "env:WORK_KEY", CredentialRequired: true,
		Models: []InstanceModelEntry{{ID: "gpt-5.5"}, {ID: "gpt-4o", Disabled: true}},
	})
	if want := `"models":[{"id":"gpt-5.5"},{"id":"gpt-4o","disabled":true}]`; !strings.Contains(got, want) {
		t.Fatalf("marshal=%s missing %s", got, want)
	}
	params := InstanceSetModelDisabledParams{Name: "work", Model: "gpt-4o", Disabled: true}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	if got := string(raw); got != `{"name":"work","model":"gpt-4o","disabled":true}` {
		t.Fatalf("params marshal=%s", got)
	}
}
