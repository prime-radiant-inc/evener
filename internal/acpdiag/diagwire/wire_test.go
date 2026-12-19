package diagwire

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpdiag/diagfixture"
)

func jsonKeys(t *testing.T, typ reflect.Type) map[string]bool {
	t.Helper()
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
	}
	keys := map[string]bool{}
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			t.Fatalf("%s.%s has no json name", typ, f.Name)
		}
		keys[name] = true
	}
	return keys
}

func camelCase(snake string) string {
	parts := strings.Split(snake, "_")
	for i := 1; i < len(parts); i++ {
		parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
	}
	return strings.Join(parts, "")
}

func TestHarnessDiagnosticWireMirrorsTheRecord(t *testing.T) {
	field := func(parent reflect.Type, name string) reflect.Type {
		f, ok := parent.FieldByName(name)
		if !ok {
			t.Fatalf("%s has no field %s", parent, name)
		}
		return f.Type
	}
	diag := reflect.TypeFor[acpdiag.Diagnostic]()
	res := reflect.TypeFor[acpdiag.Resolution]()
	pairs := []struct {
		name      string
		record    reflect.Type
		wire      reflect.Type
		extraWire []string
	}{
		{"Diagnostic", diag, reflect.TypeFor[appwire.HarnessDiagnostic](), []string{"headline"}},
		{"Resolution", res, reflect.TypeFor[appwire.HarnessResolution](), nil},
		{"Exit", field(diag, "Exit"), reflect.TypeFor[appwire.HarnessExit](), nil},
		{"Peer", field(diag, "Peer"), reflect.TypeFor[appwire.HarnessPeerError](), nil},
		{"DeclaredEnv", field(diag, "DeclaredEnv"), reflect.TypeFor[appwire.HarnessEnvName](), nil},
		{"Missing", field(res, "Missing"), reflect.TypeFor[appwire.HarnessMissing](), nil},
		{"Shadowed", field(res, "Shadowed"), reflect.TypeFor[appwire.HarnessCandidate](), nil},
	}
	for _, p := range pairs {
		want := map[string]bool{}
		for k := range jsonKeys(t, p.record) {
			want[camelCase(k)] = true
		}
		for _, k := range p.extraWire {
			want[k] = true
		}
		got := jsonKeys(t, p.wire)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: wire keys %v, want %v", p.name, got, want)
		}
	}
}

// zeroLeaves lists the paths of leaves in v that hold their zero value.
func zeroLeaves(v reflect.Value, path string) []string {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return []string{path}
		}
		return zeroLeaves(v.Elem(), path)
	case reflect.Struct:
		var out []string
		for i := range v.NumField() {
			out = append(out, zeroLeaves(v.Field(i), path+"."+v.Type().Field(i).Name)...)
		}
		return out
	case reflect.Slice:
		if v.Len() == 0 {
			return []string{path}
		}
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return nil
		}
		var out []string
		for i := range v.Len() {
			out = append(out, zeroLeaves(v.Index(i), path+"[]")...)
		}
		return out
	}
	if v.IsZero() {
		return []string{path}
	}
	return nil
}

func TestHarnessDiagnosticWireCarriesEveryField(t *testing.T) {
	d := diagfixture.Recorded(t, "fixture")
	w := Wire(d)
	if zeros := zeroLeaves(reflect.ValueOf(w), "w"); len(zeros) != 0 {
		t.Fatalf("wire leaves left zero: %v", zeros)
	}
	if w.Time != d.Time.UnixMilli() {
		t.Fatalf("Time = %d, want %d", w.Time, d.Time.UnixMilli())
	}
	if w.Headline != acpdiag.Headline(d) {
		t.Fatalf("Headline = %q, want %q", w.Headline, acpdiag.Headline(d))
	}
	var got, want any
	if err := json.Unmarshal(w.Peer.Data, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(d.Peer.Data, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Peer.Data = %s, want %s", w.Peer.Data, d.Peer.Data)
	}
}

func TestHarnessDiagnosticWireSummaryOmitsDetail(t *testing.T) {
	data, err := json.Marshal(Wire(diagfixture.Recorded(t, "fixture").Summary()))
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"path", "account", "declaredEnv", "peer", "stderr", "error"} {
		if _, ok := keys[k]; ok {
			t.Errorf("summary carries detail key %q", k)
		}
	}
	for _, k := range []string{"class", "headline", "nextStep", "exit", "resolution"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("summary lacks key %q", k)
		}
	}
	for _, m := range diagfixture.Markers {
		if bytes.Contains(data, []byte(m)) {
			t.Errorf("summary carries marker %q", m)
		}
	}
}

func TestHarnessDiagnosticWireOmitsZeroTime(t *testing.T) {
	data, err := json.Marshal(Wire(acpdiag.Diagnostic{ID: "fixture"}))
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["time"]; ok {
		t.Fatalf("zero time reached the wire: %s", data)
	}
}
