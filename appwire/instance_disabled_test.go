package appwire

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestInstanceDisabledWire(t *testing.T) {
	in := InstanceListResponse{Instances: []InstanceEntry{{
		Name: "work", ProviderID: "openai", Protocol: "openai-chat", Auth: "bearer",
		Disabled: true, BaseURLIsDefault: true, CredentialRequired: true,
	}}}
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
	params := InstanceSetDisabledParams{Name: "work", Disabled: true, OriginClientId: "tab"}
	raw, err = json.Marshal(params)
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
