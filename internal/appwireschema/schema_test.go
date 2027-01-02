package main

import (
	"bytes"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appwiregen"
)

const committedSchema = "../../docs/appwire-protocol.json"

func buildSchema(t *testing.T) Schema {
	t.Helper()
	schema, err := build(appwiregen.UncataloguedRoots()...)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestEveryCatalogEntryIsDescribed(t *testing.T) {
	schema := buildSchema(t)
	var methods, wantMethods, notifications, wantNotifications []string
	for _, m := range schema.Methods {
		methods = append(methods, m.Name)
	}
	for _, m := range appwire.Methods {
		wantMethods = append(wantMethods, m.Name)
	}
	for _, n := range schema.Notifications {
		notifications = append(notifications, n.Name)
	}
	for _, n := range appwire.Notifications {
		wantNotifications = append(wantNotifications, n.Name)
	}
	if !slices.Equal(methods, wantMethods) {
		t.Errorf("methods = %v, want %v", methods, wantMethods)
	}
	if !slices.Equal(notifications, wantNotifications) {
		t.Errorf("notifications = %v, want %v", notifications, wantNotifications)
	}
}

// scalarTypes are the type expressions that name no entry of Schema.Types.
var scalarTypes = []string{
	"string", "bool", "int", "int8", "int16", "int32", "int64",
	"uint", "uint8", "uint16", "uint32", "uint64", "float32", "float64",
	"bytes", "time", "json",
}

// namedType strips the pointer, slice and map wrappers off a type expression.
func namedType(expr string) string {
	for {
		before := expr
		for _, prefix := range []string{"*", "[]", "map[string]"} {
			expr = strings.TrimPrefix(expr, prefix)
		}
		if expr == before {
			return expr
		}
	}
}

func TestEveryReferencedTypeIsDefined(t *testing.T) {
	schema := buildSchema(t)
	defined := func(where, expr string) {
		name := namedType(expr)
		if slices.Contains(scalarTypes, name) {
			return
		}
		if _, ok := schema.Types[name]; !ok {
			t.Errorf("%s names type %q, which types does not define", where, expr)
		}
	}
	for _, m := range schema.Methods {
		defined(m.Name+" params", m.Params)
		if len(m.ResultArms) == 0 {
			defined(m.Name+" result", m.Result)
		}
		for _, arm := range m.ResultArms {
			defined(m.Name+" result arm", arm)
		}
	}
	for _, n := range schema.Notifications {
		defined(n.Name+" payload", n.Payload)
	}
	for name, typ := range schema.Types {
		for _, f := range typ.Fields {
			defined(name+"."+f.Name, f.Type)
		}
	}
}

func TestUnionResultsNameEveryArm(t *testing.T) {
	schema := buildSchema(t)
	unions := 0
	for _, m := range schema.Methods {
		arms, isUnion := appwire.MethodResultArms[m.Name]
		if !isUnion {
			if m.ResultArms != nil {
				t.Errorf("%s has result arms %v but its result is no union", m.Name, m.ResultArms)
			}
			continue
		}
		unions++
		if m.Result != "" {
			t.Errorf("%s names both a result and result arms", m.Name)
		}
		var want []string
		for _, arm := range arms {
			goType := reflect.TypeOf(arm)
			want = append(want, goType.Name())
			if got := schema.Types[goType.Name()].Constants; !maps.Equal(got, appwire.StringDiscriminators[goType]) {
				t.Errorf("%s constants = %v, want %v", goType.Name(), got, appwire.StringDiscriminators[goType])
			}
		}
		if !slices.Equal(m.ResultArms, want) {
			t.Errorf("%s result arms = %v, want %v", m.Name, m.ResultArms, want)
		}
	}
	if unions != len(appwire.MethodResultArms) {
		t.Errorf("described %d union results, want %d", unions, len(appwire.MethodResultArms))
	}
}

func TestErrorPayloadsAreIncluded(t *testing.T) {
	schema := buildSchema(t)
	want := []string{"WireError", "ErrorInfo"}
	for _, root := range appwiregen.ErrorDataRoots {
		want = append(want, reflect.TypeOf(root).Name())
	}
	for _, name := range want {
		if _, ok := schema.Types[name]; !ok {
			t.Errorf("types lacks %s", name)
		}
	}
	if len(schema.Types["ErrorInfo"].Values) == 0 {
		t.Error("ErrorInfo lists no values")
	}
}

// The wire rules a plain reading of the Go structs would get wrong.
func TestCustomWireRulesAreDescribed(t *testing.T) {
	schema := buildSchema(t)
	field := func(typeName, name string) Field {
		t.Helper()
		for _, f := range schema.Types[typeName].Fields {
			if f.Name == name {
				return f
			}
		}
		t.Fatalf("%s has no field %s", typeName, name)
		return Field{}
	}

	if got := field("LaunchConfigLayer", "modelFallbacks").Omit; got != "zero" {
		t.Errorf("modelFallbacks omit = %q, want zero", got)
	}
	if got := field("ThreadReadParams", "windowTransfer"); got.Type != "*ThreadWindowTransfer" || got.Omit != "empty" || got.Doc == "" {
		t.Errorf("windowTransfer = %+v", got)
	}
	var custom []string
	for name, typ := range schema.Types {
		if typ.CustomEncoding {
			custom = append(custom, name)
		}
	}
	slices.Sort(custom)
	if !slices.Equal(custom, []string{"NavigationInvalidationTarget"}) {
		t.Errorf("types with custom encoding = %v", custom)
	}
	var extra []string
	for name, typ := range schema.Types {
		if typ.ExtraKeys {
			extra = append(extra, name)
		}
	}
	slices.Sort(extra)
	if !slices.Equal(extra, []string{"ThreadStartPartialErrorData"}) {
		t.Errorf("types with extra keys = %v", extra)
	}
	for _, m := range schema.Methods {
		if m.Name == appwire.MethodEvenerHostRequest && m.Result != "json" {
			t.Errorf("forwarded result = %q, want json", m.Result)
		}
	}
}

// A nullable array means something different when it is null than when it is
// empty, so a reader must be told which fields those are.
func TestNullableFieldsAreMarked(t *testing.T) {
	var nullable []string
	for name, typ := range buildSchema(t).Types {
		for _, f := range typ.Fields {
			if f.Nullable {
				nullable = append(nullable, name+"."+f.Name)
			}
		}
	}
	slices.Sort(nullable)
	if want := []string{"SessionTasksResponse.data", "TaskListResponse.data"}; !slices.Equal(nullable, want) {
		t.Errorf("nullable fields = %v, want %v", nullable, want)
	}
}

// Clients share these value sets whether or not a wire field has the type.
func TestSharedEnumsAreDescribed(t *testing.T) {
	schema := buildSchema(t)
	want := map[string][]string{"SteeringKind": events.AllSteeringKinds}
	for _, enum := range appwiregen.StringEnums {
		want[enum.TypeName] = enum.Values
	}
	for name, values := range want {
		if got := schema.Types[name]; got.Kind != "string" || !slices.Equal(got.Values, values) {
			t.Errorf("%s = %s %v, want string %v", name, got.Kind, got.Values, values)
		}
	}
}

func TestErrorDataNamesTheErrorPayloads(t *testing.T) {
	schema := buildSchema(t)
	var want []string
	for _, root := range appwiregen.ErrorDataRoots {
		want = append(want, reflect.TypeOf(root).Name())
	}
	slices.Sort(want)
	if !slices.Equal(schema.ErrorData, want) {
		t.Errorf("errorData = %v, want %v", schema.ErrorData, want)
	}
	for _, name := range schema.ErrorData {
		if !slices.ContainsFunc(schema.Types[name].Fields, func(f Field) bool { return f.Name == "evenerErrorInfo" }) {
			t.Errorf("%s has no evenerErrorInfo to tell its refusal by", name)
		}
	}
}

type customEncoded struct{}

func (customEncoded) MarshalJSON() ([]byte, error) { return []byte(`1`), nil }

type holdsCustomEncoded struct {
	Value customEncoded `json:"value"`
}

func TestUnacknowledgedCustomJSONIsRefused(t *testing.T) {
	if _, err := build(holdsCustomEncoded{}); err == nil {
		t.Fatal("an unacknowledged MarshalJSON did not fail the build")
	}
}

// WireError here shares its name with appwire.WireError, which is a root.
type WireError struct {
	Other string `json:"other"`
}

func TestTwoTypesWithOneNameAreRefused(t *testing.T) {
	if _, err := build(appwire.WireError{}, WireError{}); err == nil {
		t.Fatal("two types named WireError did not fail the build")
	}
}

func TestGeneratedFileCurrent(t *testing.T) {
	want, err := encode(buildSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(committedSchema)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("docs/appwire-protocol.json stale: run `make generate`")
	}
}

func TestRunWritesSchema(t *testing.T) {
	if got := run(nil, io.Discard); got != 2 {
		t.Errorf("missing -out exit = %d, want 2", got)
	}
	if got := run([]string{"-bogus"}, io.Discard); got != 2 {
		t.Errorf("bad flag exit = %d, want 2", got)
	}
	if got := run([]string{"-out", t.TempDir()}, io.Discard); got != 1 {
		t.Errorf("unwritable -out exit = %d, want 1", got)
	}
	out := filepath.Join(t.TempDir(), "schema.json")
	if got := run([]string{"-out", out}, io.Discard); got != 0 {
		t.Fatalf("exit = %d, want 0", got)
	}
	written, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := os.ReadFile(committedSchema)
	if err != nil || !bytes.Equal(written, committed) {
		t.Fatal("run wrote something other than the committed schema")
	}
}
