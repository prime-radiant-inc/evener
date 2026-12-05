package main

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appwiregen"
)

const (
	committedSources = "../../ios/Packages/EvenerKit/Sources/AppWireTypes/Generated"
	committedTests   = "../../ios/Packages/EvenerKit/Tests/AppWireTypesTests"
)

// TestGeneratedFilesCurrent is the drift test: the Swift sources, the test
// dispatch file and the conformance corpus are committed, and this fails the
// moment the catalog changes without a regeneration.
func TestGeneratedFilesCurrent(t *testing.T) {
	out := generate()
	assertDirHolds(t, committedSources, out.sources)
	assertDirHolds(t, filepath.Join(committedTests, "Generated"), out.testSources)
	corpus, err := os.ReadFile(filepath.Join(committedTests, "Fixtures", corpusFileName))
	if err != nil || !bytes.Equal(corpus, out.corpus) {
		t.Fatal("conformance.json stale: run `make generate`")
	}
}

func assertDirHolds(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var committed []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".swift") {
			committed = append(committed, entry.Name())
		}
	}
	var want []string
	for name := range files {
		want = append(want, name)
	}
	sort.Strings(want)
	if !slices.Equal(committed, want) {
		t.Fatalf("%s holds %v, want %v: run `make generate`", dir, committed, want)
	}
	for name, content := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != content {
			t.Fatalf("%s stale: run `make generate`", filepath.Join(dir, name))
		}
	}
}

func TestRunWritesEveryOutput(t *testing.T) {
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stderr.Close() })
	if got := run(nil, stderr); got != 2 {
		t.Fatalf("missing flags exit = %d, want 2", got)
	}
	if got := run([]string{"-bogus"}, stderr); got != 2 {
		t.Fatalf("bad flag exit = %d, want 2", got)
	}

	sources := filepath.Join(t.TempDir(), "Generated")
	tests := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tests, "Fixtures"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sources, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(sources, "WireTypesRemoved.swift")
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run([]string{"-sources", sources, "-tests", tests}, stderr); got != 0 {
		t.Fatalf("exit = %d, want 0", got)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("a Swift file from an earlier run survived regeneration")
	}
	out := generate()
	assertDirHolds(t, sources, out.sources)
	assertDirHolds(t, filepath.Join(tests, "Generated"), out.testSources)
	if _, err := os.Stat(filepath.Join(tests, "Fixtures", corpusFileName)); err != nil {
		t.Fatalf("corpus not written: %v", err)
	}
}

type embeddedBase struct {
	Shared   string `json:"shared"`
	Inner    string `json:"inner"`
	Untagged string
}

type EmbeddedTagged struct {
	Conflict string `json:"conflict"`
}

type EmbeddedUntagged struct {
	Conflict string
}

type flattening struct {
	embeddedBase
	EmbeddedTagged
	EmbeddedUntagged
	Shared  string `json:"shared"`
	Named   embeddedBase
	Skipped string `json:"-"`
	hidden  string
}

// The generator's field list is exactly the members encoding/json writes,
// so it is checked against encoding/json itself: an outer field hides a
// deeper one of the same name, a tagged field beats an untagged one at the
// same depth, unexported embedded structs still contribute their exported
// fields, and json:"-" and unexported fields are absent.
func TestWireFieldsMatchEncodingJSON(t *testing.T) {
	value := flattening{
		embeddedBase:     embeddedBase{Shared: "deep", Inner: "inner", Untagged: "untagged"},
		EmbeddedTagged:   EmbeddedTagged{Conflict: "tagged"},
		EmbeddedUntagged: EmbeddedUntagged{Conflict: "untagged"},
		Shared:           "outer",
		Skipped:          "skipped",
		hidden:           "hidden",
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		t.Fatal(err)
	}
	var want []string
	for name := range members {
		want = append(want, name)
	}
	sort.Strings(want)

	var got []string
	for _, f := range wireFields(reflect.TypeFor[flattening]()) {
		got = append(got, f.name)
	}
	sorted := slices.Clone(got)
	sort.Strings(sorted)
	if !slices.Equal(sorted, want) {
		t.Fatalf("wireFields = %v, encoding/json writes %v", got, want)
	}
	if string(members["shared"]) != `"outer"` || string(members["conflict"]) != `"tagged"` {
		t.Fatalf("encoding/json resolved conflicts differently than the test assumes: %s", data)
	}
	for _, f := range wireFields(reflect.TypeFor[flattening]()) {
		if f.name == "shared" && len(f.index) != 1 {
			t.Fatalf("shared resolved to the embedded field at index %v", f.index)
		}
		if f.name == "conflict" && f.field.Tag.Get("json") != "conflict" {
			t.Fatal("conflict resolved to the untagged field")
		}
	}
}

func TestIdentifierFromWire(t *testing.T) {
	cases := []struct{ wire, want string }{
		{"generation_id", "generationId"},
		{"threadId", "threadId"},
		{"exportATIFPath", "exportATIFPath"},
		{"Name", "name"},
		{"URL", "url"},
		{"URLPath", "urlPath"},
		{"attempted-failed", "attemptedFailed"},
		{"hub.toml-fingerprint", "hubTomlFingerprint"},
		{"evener/thread/history/read", "evenerThreadHistoryRead"},
		{"evener/auth/apiKey/set", "evenerAuthApiKeySet"},
		{"thread/reasoning-effort/set", "threadReasoningEffortSet"},
		{"404", "_404"},
		{"", "fallback"},
		{"--", "fallback"},
	}
	for _, c := range cases {
		if got := identifierFromWire(c.wire, "fallback"); got != c.want {
			t.Errorf("identifierFromWire(%q) = %q, want %q", c.wire, got, c.want)
		}
	}
}

// An open enum held in an Optional resolves `.none` to nil before its own
// static member, so no generated value is ever named none.
func TestEnumMembersNeverNamedNone(t *testing.T) {
	values := enumValues([]string{"automatic", "none", "None", "--none--"}, nil)
	var members []string
	for _, v := range values {
		members = append(members, v.member)
	}
	if want := []string{"automatic", "noneValue", "noneValue2", "noneValue3"}; !slices.Equal(members, want) {
		t.Fatalf("members = %v, want %v", members, want)
	}
	model := buildCatalog()
	renamed := 0
	for _, enum := range model.reg.enums {
		for _, v := range enum.values {
			if v.member == "none" {
				t.Errorf("%s declares a member named none", enum.name)
			}
			if v.value == "none" {
				renamed++
				if v.member != "noneValue" {
					t.Errorf("%s names the value none %s, want noneValue", enum.name, v.member)
				}
			}
		}
	}
	if renamed == 0 {
		t.Fatal("no catalog enum has the value none; the rule is untested against real types")
	}
}

func TestUniqueNameResolvesCollisionsInOrder(t *testing.T) {
	used := map[string]bool{}
	reserved := map[string]bool{"rawValue": true}
	got := []string{
		uniqueName("fooBar", used, reserved),
		uniqueName("fooBar", used, reserved),
		uniqueName("fooBar", used, reserved),
		uniqueName("rawValue", used, reserved),
	}
	if want := []string{"fooBar", "fooBar2", "fooBar3", "rawValue2"}; !slices.Equal(got, want) {
		t.Fatalf("uniqueName sequence = %v, want %v", got, want)
	}
}

func TestEscapedBackticksKeywordsOnly(t *testing.T) {
	if got := escaped("default"); got != "`default`" {
		t.Fatalf("escaped(default) = %s", got)
	}
	if got := escaped("defaults"); got != "defaults" {
		t.Fatalf("escaped(defaults) = %s", got)
	}
}

func TestSwiftTypeNameAvoidsSystemNames(t *testing.T) {
	cases := map[string]string{
		"ThreadItem":   "ThreadItem",
		"Thread":       "WireThread",
		"Task":         "WireTask",
		"Notification": "AppWireNotification",
	}
	for goName, want := range cases {
		if got := swiftTypeName(goName); got != want {
			t.Errorf("swiftTypeName(%s) = %s, want %s", goName, got, want)
		}
	}
	model := buildCatalog()
	for name := range model.reg.structs {
		if shadowingNames[name] || handwrittenSwiftNames[name] {
			t.Errorf("generated struct %s shadows a system or hand-written type", name)
		}
	}
	for name := range model.reg.enums {
		if shadowingNames[name] || handwrittenSwiftNames[name] {
			t.Errorf("generated enum %s shadows a system or hand-written type", name)
		}
	}
}

type tagRules struct {
	Plain       string            `json:"plain"`
	Empty       string            `json:"empty,omitempty"`
	Zero        int               `json:"zero,omitzero"`
	Pointer     *int              `json:"pointer"`
	PointerOmit *string           `json:"pointer_omit,omitempty"`
	Nested      flatLeaf          `json:"nested,omitempty"` //nolint:modernize // pins that omitempty never drops a struct
	NestedZero  flatLeaf          `json:"nested_zero,omitzero"`
	When        time.Time         `json:"when,omitempty"` //nolint:modernize // pins that omitempty never drops a time
	Nullable    []string          `json:"nullable" appwire:"nullable"`
	Bytes       []byte            `json:"bytes"`
	Raw         json.RawMessage   `json:"raw,omitempty"`
	Anything    any               `json:"anything"`
	Counts      map[string]uint16 `json:"counts"`
	Ratio       float32           `json:"ratio"`
	ZeroList    []string          `json:"zero_list,omitzero"`
	ZeroMap     map[string]int    `json:"zero_map,omitzero"`
}

type flatLeaf struct {
	Value string `json:"value"`
}

// Each Go tag maps to the Swift encoding rule that writes what Go writes:
// omitempty never drops a struct, pointers become Optionals, and the
// nullable annotation and omitzero on a collection keep nil distinct from
// empty.
func TestFieldRulesMirrorGoTags(t *testing.T) {
	reg := newRegistry()
	reg.addStruct(reflect.TypeFor[tagRules]())
	fields := map[string]fieldModel{}
	for _, f := range reg.structs["tagRules"].fields {
		fields[f.jsonName] = f
	}
	cases := []struct {
		json     string
		decl     string
		optional bool
		omit     omitRule
	}{
		{"plain", "String", false, omitNever},
		{"empty", "String", false, omitEmpty},
		{"zero", "Int", false, omitZero},
		{"pointer", "Int", true, omitNever},
		{"pointer_omit", "String", true, omitEmpty},
		{"nested", "flatLeaf", false, omitNever},
		{"nested_zero", "flatLeaf", false, omitZero},
		{"when", "String", false, omitNever},
		{"nullable", "[String]", true, omitNever},
		{"bytes", "Data", false, omitNever},
		{"raw", "JSONValue", false, omitEmpty},
		{"anything", "JSONValue", false, omitNever},
		{"counts", "[String: UInt]", false, omitNever},
		{"ratio", "Double", false, omitNever},
		// omitzero leaves a nil collection out and writes an empty one as []
		// or {}, so only an Optional can say both.
		{"zero_list", "[String]", true, omitEmpty},
		{"zero_map", "[String: Int]", true, omitEmpty},
	}
	for _, c := range cases {
		f, ok := fields[c.json]
		if !ok {
			t.Errorf("field %s missing", c.json)
			continue
		}
		if f.typ.decl() != c.decl || f.optional != c.optional || f.omit != c.omit {
			t.Errorf("%s = %s optional=%v omit=%v, want %s optional=%v omit=%v", c.json, f.typ.decl(), f.optional, f.omit, c.decl, c.optional, c.omit)
		}
	}
	if fields["when"].zero() != swiftStringLiteral(goZeroTime) {
		t.Errorf("a time field defaults to %s, want Go's zero time", fields["when"].zero())
	}
}

type cycleNode struct {
	Name     string         `json:"name"`
	Next     *cycleNode     `json:"next,omitempty"`
	Children []cycleNode    `json:"children"`
	Partner  *cyclePartner  `json:"partner"`
	Leaf     *flatLeaf      `json:"leaf"`
	ByName   map[string]int `json:"by_name"`
}

type cyclePartner struct {
	Back *cycleNode `json:"back"`
}

// Only a pointer that closes a cycle of value types is boxed; arrays already
// store out of line and a pointer to an unrelated type needs nothing.
func TestBoxCyclesBoxesOnlyCycleEdges(t *testing.T) {
	reg := newRegistry()
	reg.addStruct(reflect.TypeFor[cycleNode]())
	reg.boxCycles()
	boxed := map[string]bool{}
	for _, name := range []string{"cycleNode", "cyclePartner"} {
		for _, f := range reg.structs[name].fields {
			if f.boxed {
				boxed[name+"."+f.jsonName] = true
			}
		}
	}
	want := map[string]bool{"cycleNode.next": true, "cycleNode.partner": true, "cyclePartner.back": true}
	if !reflect.DeepEqual(boxed, want) {
		t.Fatalf("boxed fields = %v, want %v", boxed, want)
	}
	source := emitStruct(reg.structs["cycleNode"])
	if !strings.Contains(source, "private var _next: WireBox<cycleNode>?") {
		t.Fatalf("boxed field has no box storage:\n%s", source)
	}
	if !reg.anyBoxed() {
		t.Fatal("anyBoxed is false with boxed fields")
	}
}

func TestCatalogGeneratesNoBoxForTodaysTypes(t *testing.T) {
	model := buildCatalog()
	if _, ok := sourceFiles(model)["WireBox.swift"]; ok != model.reg.anyBoxed() {
		t.Fatal("WireBox.swift is emitted exactly when a field is boxed")
	}
}

// Every catalog entry has a typed handle whose member keeps every segment of
// the wire name, and no two handles share a member.
func TestCatalogHandlesCoverEveryEntry(t *testing.T) {
	model := buildCatalog()
	if len(model.methods) != len(appwire.Methods) {
		t.Fatalf("%d method handles for %d methods", len(model.methods), len(appwire.Methods))
	}
	members := map[string]bool{}
	for i, m := range model.methods {
		if m.wire != appwire.Methods[i].Name {
			t.Fatalf("handle %d names %s, want %s", i, m.wire, appwire.Methods[i].Name)
		}
		if m.member != identifierFromWire(m.wire, "") {
			t.Errorf("handle for %s is %s, want every segment kept", m.wire, m.member)
		}
		if members[m.member] {
			t.Errorf("two methods share handle %s", m.member)
		}
		members[m.member] = true
	}
	if len(model.notifications) != len(appwire.Notifications) {
		t.Fatalf("%d notification handles for %d notifications", len(model.notifications), len(appwire.Notifications))
	}
	for i, n := range model.notifications {
		if n.wire != appwire.Notifications[i].Name {
			t.Fatalf("handle %d names %s, want %s", i, n.wire, appwire.Notifications[i].Name)
		}
	}
	for _, m := range appwire.Methods {
		if reflect.TypeOf(m.Params) == emptyParamsType {
			index := slices.IndexFunc(model.methods, func(e catalogEntry) bool { return e.wire == m.Name })
			if model.methods[index].params != noParams {
				t.Errorf("%s takes EmptyParams but its handle takes %s", m.Name, model.methods[index].params)
			}
		}
	}
}

// Each union result is an enum over exactly the arms Go registers, and the
// corpus covers every arm and an unknown one.
func TestUnionResultsCoverEveryArm(t *testing.T) {
	model := buildCatalog()
	if len(model.unions) != len(appwire.MethodResultArms) {
		t.Fatalf("%d union results for %d registered", len(model.unions), len(appwire.MethodResultArms))
	}
	var corpus struct{ Cases []corpusCase }
	if err := json.Unmarshal(buildCorpus(model), &corpus); err != nil {
		t.Fatal(err)
	}
	for _, union := range model.unions {
		arms := appwire.MethodResultArms[union.method]
		if len(union.arms) != len(arms) {
			t.Errorf("%s has %d arms, Go registers %d", union.name, len(union.arms), len(arms))
		}
		covered := map[string]bool{}
		for _, c := range corpus.Cases {
			if c.Type == union.name {
				covered[c.Arm] = true
			}
		}
		for _, arm := range union.arms {
			if !covered[arm.typeName] {
				t.Errorf("corpus has no %s case for arm %s", union.name, arm.typeName)
			}
		}
		if !covered["unknown"] {
			t.Errorf("corpus has no unknown-arm case for %s", union.name)
		}
	}
}

// The corpus holds a full and a zero value of every generated struct, a
// known and an unknown value of every enum, and every hand-written type.
func TestCorpusCoversEveryGeneratedType(t *testing.T) {
	model := buildCatalog()
	var corpus struct{ Cases []corpusCase }
	if err := json.Unmarshal(buildCorpus(model), &corpus); err != nil {
		t.Fatal(err)
	}
	variants := map[string]map[string]bool{}
	for _, c := range corpus.Cases {
		if variants[c.Type] == nil {
			variants[c.Type] = map[string]bool{}
		}
		variants[c.Type][c.Variant] = true
	}
	for name := range model.reg.structs {
		if !variants[name]["full"] || !variants[name]["zero"] {
			t.Errorf("corpus lacks a full or zero %s", name)
		}
	}
	for name := range model.reg.enums {
		if !variants[name]["known"] || !variants[name]["unknown"] {
			t.Errorf("corpus lacks a known or unknown %s", name)
		}
	}
	for goType := range handwrittenTypes {
		if len(variants[model.reg.byType[goType]]) != len(handwrittenCorpus[goType]) {
			t.Errorf("corpus lacks the shapes of hand-written %s", goType.Name())
		}
	}
}

// A full corpus value sets every field, so a generated struct whose field
// the filler skipped would round-trip an incomplete value unnoticed.
func TestFullCorpusValuesSetEveryMember(t *testing.T) {
	model := buildCatalog()
	var corpus struct{ Cases []corpusCase }
	if err := json.Unmarshal(buildCorpus(model), &corpus); err != nil {
		t.Fatal(err)
	}
	for _, c := range corpus.Cases {
		if c.Variant != "full" {
			continue
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(c.JSON, &members); err != nil {
			t.Fatalf("%s full is not an object: %v", c.Type, err)
		}
		for _, f := range model.reg.structs[c.Type].fields {
			if _, ok := members[f.jsonName]; !ok {
				t.Errorf("%s full omits %s", c.Type, f.jsonName)
			}
		}
	}
}

type customEncoded struct {
	Value string `json:"value"`
}

func (customEncoded) MarshalJSON() ([]byte, error) { return []byte(`"custom"`), nil }

type holdsCustomEncoded struct {
	Custom customEncoded `json:"custom"`
}

// A reachable type that writes its own JSON stops generation until custom.go
// says how it shapes the wire.
func TestCheckCustomJSONRejectsUnaccountedTypes(t *testing.T) {
	reg := newRegistry()
	reg.addStruct(reflect.TypeFor[holdsCustomEncoded]())
	defer func() {
		if recover() == nil {
			t.Fatal("an unaccounted MarshalJSON did not stop generation")
		}
	}()
	reg.checkCustomJSON()
}

// Every entry in custom.go is reached by the catalog and really has a custom
// JSON method, so the tables never describe a type that no longer needs it.
func TestCustomJSONTablesHaveNoDeadEntries(t *testing.T) {
	model := buildCatalog()
	var listed []reflect.Type
	for goType := range shapePreservingJSON {
		listed = append(listed, goType)
	}
	for goType := range extraKeysJSON {
		listed = append(listed, goType)
	}
	for goType := range handwrittenTypes {
		listed = append(listed, goType)
	}
	for goType := range wireExtraFields {
		listed = append(listed, goType)
	}
	for goType := range fieldOverrides {
		listed = append(listed, goType)
	}
	for _, goType := range listed {
		if !model.reg.seen[goType] {
			t.Errorf("custom.go lists %s, which the catalog does not reach", goType)
		}
		if customJSONMethod(goType) == "" {
			t.Errorf("custom.go lists %s, which has no custom JSON method", goType)
		}
	}
	for goType := range wireExtraFields {
		if _, ok := shapePreservingJSON[goType]; !ok {
			t.Errorf("%s has extra wire fields but no shapePreservingJSON entry saying why", goType)
		}
	}
	for goType := range fieldOverrides {
		if _, ok := shapePreservingJSON[goType]; !ok {
			t.Errorf("%s has field overrides but no shapePreservingJSON entry saying why", goType)
		}
	}
}

// The shared enum table and the Swift enums agree, and an enum that has a Go
// value list takes exactly that list.
func TestStringEnumsUseGoValueLists(t *testing.T) {
	model := buildCatalog()
	for _, listed := range appwiregen.StringEnums {
		enum, ok := model.reg.enums[swiftTypeName(listed.TypeName)]
		if !ok {
			t.Errorf("no Swift enum for %s", listed.TypeName)
			continue
		}
		var values []string
		for _, v := range enum.values {
			values = append(values, v.value)
		}
		if !slices.Equal(values, listed.Values) {
			t.Errorf("%s values = %v, want %v", listed.TypeName, values, listed.Values)
		}
	}
	info, ok := model.reg.enums["ErrorInfo"]
	if !ok {
		t.Fatal("no ErrorInfo enum")
	}
	if !slices.ContainsFunc(info.values, func(v enumValue) bool { return v.value == string(appwire.ErrorInvalidParams) }) {
		t.Fatal("ErrorInfo lacks invalidParams")
	}
}

// Every struct in package appwire that carries evenerErrorInfo, directly or
// by embedding ErrorData, is error data a client decodes from error.data, so
// each is a generated root.
func TestErrorDataRootsCoverEveryErrorDataStruct(t *testing.T) {
	root, ok := appwiregen.ModuleRoot()
	if !ok {
		t.Fatal("no module root")
	}
	files, err := filepath.Glob(filepath.Join(root, "appwire", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			spec, ok := node.(*ast.TypeSpec)
			if !ok || !spec.Name.IsExported() {
				return true
			}
			fields, ok := spec.Type.(*ast.StructType)
			if !ok {
				return true
			}
			for _, field := range fields.Fields.List {
				ident, ok := field.Type.(*ast.Ident)
				if !ok {
					continue
				}
				embedsErrorData := len(field.Names) == 0 && ident.Name == "ErrorData"
				carriesInfo := len(field.Names) == 1 && field.Names[0].Name == "EvenerErrorInfo" && ident.Name == "ErrorInfo"
				if embedsErrorData || carriesInfo {
					found = append(found, spec.Name.Name)
					break
				}
			}
			return true
		})
	}
	listed := map[string]bool{}
	for _, v := range errorDataRoots {
		listed[reflect.TypeOf(v).Name()] = true
	}
	sort.Strings(found)
	var missing []string
	for _, name := range found {
		if !listed[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("errorDataRoots lacks %v", missing)
	}
	if len(listed) != len(found) {
		t.Fatalf("errorDataRoots lists %d types, appwire declares %d error data structs %v", len(listed), len(found), found)
	}
	model := buildCatalog()
	for name := range listed {
		if model.reg.structs[name] == nil {
			t.Errorf("no generated struct for %s", name)
		}
	}
}

// The navigation snapshot metadata, the unauthenticated bootstrap bodies and
// the JSON-RPC error envelope reach no catalog entry, yet clients decode them.
func TestSwiftOnlyRootsAreGenerated(t *testing.T) {
	model := buildCatalog()
	for _, roots := range [][]any{navigationMetadataRoots, bootstrapRESTRoots, errorEnvelopeRoots} {
		for _, v := range roots {
			name := reflect.TypeOf(v).Name()
			if model.reg.structs[name] == nil {
				t.Errorf("no generated struct for %s", name)
			}
		}
	}
}

// ThreadReadParams carries windowTransfer only through its custom marshaler;
// the generated type must have it.
func TestThreadReadParamsCarriesWindowTransfer(t *testing.T) {
	model := buildCatalog()
	params := model.reg.structs["ThreadReadParams"]
	index := slices.IndexFunc(params.fields, func(f fieldModel) bool { return f.jsonName == "windowTransfer" })
	if index < 0 {
		t.Fatal("ThreadReadParams has no windowTransfer")
	}
	f := params.fields[index]
	if !f.optional || f.omit != omitEmpty || f.typ.name != "ThreadWindowTransfer" {
		t.Fatalf("windowTransfer = %+v, want an omitted-when-nil ThreadWindowTransfer", f)
	}
}
