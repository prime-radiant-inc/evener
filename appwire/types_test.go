package appwire

import (
	"encoding/json"
	"testing"
)

func TestNavigationReadParamsRequiresRepresentationVersion3(t *testing.T) {
	for _, raw := range []string{
		`{"resource":"manifest"}`,
		`{"resource":"manifest","representationVersion":1}`,
		`{"resource":"manifest","representationVersion":2}`,
		`{"resource":"manifest","representationVersion":3,"etag":"legacy"}`,
		`{"resource":"manifest","etag":"legacy"}`,
	} {
		var params NavigationReadParams
		if err := json.Unmarshal([]byte(raw), &params); err == nil {
			t.Fatalf("Unmarshal(%s) = nil, want invalid-params error", raw)
		}
	}
	var params NavigationReadParams
	if err := json.Unmarshal([]byte(`{"resource":"manifest","representationVersion":3}`), &params); err != nil {
		t.Fatalf("Unmarshal(v3) = %v, want nil", err)
	}
	// The discriminator is required on the wire: marshaling must always emit
	// it so callers cannot serialize a request the server rejects.
	raw, err := json.Marshal(NavigationReadParams{Resource: "manifest"})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal params fields: %v", err)
	}
	if _, ok := fields["representationVersion"]; !ok {
		t.Fatalf("representationVersion omitted in %s, want required discriminator", raw)
	}
}

func TestNavigationReadParamsRejectsIncompleteBase(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{
			name: "complete base with explicit zero revision",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":"e"}}`,
		},
		{
			name: "generation omitted",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"revision":0,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "revision omitted reviewer body",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","etag":"e"}}`, wantErr: true,
		},
		{
			name: "etag omitted",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0}}`, wantErr: true,
		},
		{
			name: "generation null",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":null,"revision":0,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "revision null reviewer body",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":null,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "etag null",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":null}}`, wantErr: true,
		},
		{
			name: "generation wrong type",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":1,"revision":0,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "revision wrong type",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":"0","etag":"e"}}`, wantErr: true,
		},
		{
			name: "etag wrong type",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":false}}`, wantErr: true,
		},
		{
			name: "nested unknown field",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":"e","future":true}}`, wantErr: true,
		},
		{
			name: "outer unknown field",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":"e"},"future":true}`, wantErr: true,
		},
		{
			name: "trailing value",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":0,"etag":"e"}} {}`, wantErr: true,
		},
		{
			name: "base null with whitespace",
			raw:  "{\"resource\":\"manifest\",\"representationVersion\":2,\"base\": \n null }", wantErr: true,
		},
		{
			name: "base wrong type",
			raw:  `{"resource":"manifest","representationVersion":3,"base":[]}`, wantErr: true,
		},
		{
			name: "revision above safe integer",
			raw:  `{"resource":"manifest","representationVersion":3,"base":{"generationId":"g","revision":9007199254740992,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "representation version too large",
			raw:  `{"resource":"manifest","representationVersion":256}`, wantErr: true,
		},
		{
			name: "v1 rejects base",
			raw:  `{"resource":"manifest","representationVersion":1,"base":{"generationId":"g","revision":0,"etag":"e"}}`, wantErr: true,
		},
		{
			name: "v3 rejects legacy etag",
			raw:  `{"resource":"manifest","representationVersion":3,"etag":"legacy"}`, wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var params NavigationReadParams
			err := json.Unmarshal([]byte(test.raw), &params)
			if test.wantErr {
				if err == nil {
					t.Fatal("invalid params accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("valid params rejected: %v", err)
			}
			if params.Base == nil || params.Base.GenerationID != "g" || params.Base.Revision != 0 || params.Base.ETag != "e" {
				t.Fatalf("decoded base = %+v", params.Base)
			}
		})
	}
}

// ClientMutationTurnID is a pure
// format function.
func TestClientMutationTurnID(t *testing.T) {
	cases := []struct {
		seq  uint64
		want string
	}{
		{0, "turn_m0"},
		{1, "turn_m1"},
		{42, "turn_m42"},
		{18446744073709551615, "turn_m18446744073709551615"},
	}
	for _, c := range cases {
		if got := ClientMutationTurnID(c.seq); got != c.want {
			t.Errorf("ClientMutationTurnID(%d) = %q, want %q", c.seq, got, c.want)
		}
	}
}
