package appwiregen

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestDeriveName(t *testing.T) {
	cases := []struct{ wire, suffix, want string }{
		{"thread/started", "Payload", "ThreadStartedPayload"},
		{"evener/steering/injected", "Payload", "EvenerSteeringInjectedPayload"},
		{"warning", "Payload", "WarningPayload"},
		{"ping", "Params", "PingParams"},
		{"/leading/slash", "Payload", "LeadingSlashPayload"},
		// A hyphen is a word boundary too, matching the catalog's own
		// convention (thread/reasoning-effort/set -> ThreadReasoningEffortSetParams):
		// left unsplit, it would leak into the identifier as "Reasoning-effort".
		{"thread/reasoning-effort/reset", "Payload", "ThreadReasoningEffortResetPayload"},
		{"thread/reasoning-effort/changed", "Payload", "ThreadReasoningEffortChangedPayload"},
	}
	for _, c := range cases {
		if got := DeriveName(c.wire, c.suffix); got != c.want {
			t.Errorf("DeriveName(%q, %q) = %q, want %q", c.wire, c.suffix, got, c.want)
		}
	}
}

// CommentText drops the comment markers from both doc-comment spellings, so a
// field documented with // or /* */ renders the same generated comment.
func TestCommentText(t *testing.T) {
	line := &ast.CommentGroup{List: []*ast.Comment{
		{Text: "// first line"},
		{Text: "// second line"},
	}}
	if got, want := CommentText(line), "first line\nsecond line"; got != want {
		t.Fatalf("CommentText(line comments) = %q, want %q", got, want)
	}

	block := &ast.CommentGroup{List: []*ast.Comment{
		{Text: "/* first line\n * second line */"},
	}}
	if got, want := CommentText(block), "first line\nsecond line"; got != want {
		t.Fatalf("CommentText(block comment) = %q, want %q", got, want)
	}
}

// Source resolution must not depend on the compiled-in file path: under
// -trimpath runtime.Caller returns a module-relative path that is not a real
// directory, and a resolver trusting it finds no sources at all — which
// silently strips every doc comment instead of failing. Pin the
// working-directory resolution that keeps that from happening.
func TestFindModuleRootFromWorkingDirectory(t *testing.T) {
	root, ok := FindModuleRoot(".")
	if !ok {
		t.Fatal("FindModuleRoot did not locate this module's go.mod from the test working directory")
	}
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("FindModuleRoot returned %q with no readable go.mod: %v", root, err)
	}
	if !declaresModule(data) {
		t.Fatalf("FindModuleRoot returned %q whose go.mod does not declare %s", root, modulePath)
	}
}

// A nested module on the way up (agent/ declares primeradiant.com/evener/agent)
// must not be mistaken for this module just because its path shares the prefix.
func TestDeclaresModuleRequiresExactModulePath(t *testing.T) {
	if declaresModule([]byte("module primeradiant.com/evener/agent\n\ngo 1.27\n")) {
		t.Fatal("declaresModule accepted a nested module whose path merely shares the prefix")
	}
	if !declaresModule([]byte("module primeradiant.com/evener\n\ngo 1.27\n")) {
		t.Fatal("declaresModule rejected this module's own go.mod")
	}
}

func TestFieldDocReadsDocumentedField(t *testing.T) {
	typ := reflect.TypeFor[appwire.NavigationReadParams]()
	if FieldDoc(typ.PkgPath(), typ.Name(), "Catalog") == "" {
		t.Fatal("NavigationReadParams.Catalog is documented in source but FieldDoc found nothing")
	}
	if got := FieldDoc(typ.PkgPath(), typ.Name(), "Resource"); got != "" {
		t.Fatalf("NavigationReadParams.Resource has no doc comment, FieldDoc returned %q", got)
	}
	if got := FieldDoc("main", "Anything", "Field"); got != "" {
		t.Fatalf("a package outside the module has no source, FieldDoc returned %q", got)
	}
}

// The typed constants of a Go string type are its known wire values. The
// navigation target kinds have an explicit All list in Go, so the constants
// read from source must be exactly that list, in the same order.
func TestStringConstantsMatchGoValueList(t *testing.T) {
	typ := reflect.TypeFor[appwire.NavigationTargetKind]()
	var got []string
	for _, constant := range StringConstants(typ.PkgPath(), typ.Name()) {
		got = append(got, constant.Value)
	}
	var want []string
	for _, kind := range appwire.AllNavigationTargetKinds {
		want = append(want, string(kind))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("StringConstants(NavigationTargetKind) = %v, want %v", got, want)
	}
}

// Untyped constants with a literal value are read in declaration order, with
// the doc of their spec or, for a lone declaration, of the declaration.
// Typed constants, constants that repeat an earlier spec's expression, and
// computed values are left out.
func TestCollectUntypedConstants(t *testing.T) {
	const source = `package p

// ThreadStatusLone is declared on its own.
const ThreadStatusLone = "lone"

const (
	// CodeFirst is documented.
	CodeFirst  = -32700
	CodeSecond = 7
	Typed Kind = "typed"
	Inherits
	Computed = CodeSecond + 1
	Name     = "name"
	Repeats
)
`
	file, err := parser.ParseFile(token.NewFileSet(), "p.go", source, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var got []UntypedConstant
	collectUntypedConstants(file, &got)
	want := []UntypedConstant{
		{Name: "ThreadStatusLone", Value: "lone", IsString: true, Doc: "ThreadStatusLone is declared on its own."},
		{Name: "CodeFirst", Value: "-32700", Doc: "CodeFirst is documented."},
		{Name: "CodeSecond", Value: "7"},
		{Name: "Name", Value: "name", IsString: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("collectUntypedConstants = %+v, want %+v", got, want)
	}
}

// The package-level lookup reads real source: appwire's JSON-RPC codes and
// its lone ThreadStatusRestartRequired are there with Go's own values, and no
// typed ErrorInfo constant is.
func TestUntypedConstantsReadPackageSource(t *testing.T) {
	pkg := reflect.TypeFor[appwire.ErrorInfo]().PkgPath()
	constants := UntypedConstants(pkg)
	find := func(name string) (UntypedConstant, bool) {
		index := slices.IndexFunc(constants, func(c UntypedConstant) bool { return c.Name == name })
		if index < 0 {
			return UntypedConstant{}, false
		}
		return constants[index], true
	}
	if code, ok := find("CodeInvalidRequest"); !ok || code.IsString || code.Value != strconv.Itoa(appwire.CodeInvalidRequest) {
		t.Fatalf("CodeInvalidRequest = %+v (found %v), want the integer %d", code, ok, appwire.CodeInvalidRequest)
	}
	restart, ok := find("ThreadStatusRestartRequired")
	if !ok || !restart.IsString || restart.Value != appwire.ThreadStatusRestartRequired || restart.Doc == "" {
		t.Fatalf("ThreadStatusRestartRequired = %+v (found %v), want its value and doc", restart, ok)
	}
	if _, ok := find("ErrorInvalidParams"); ok {
		t.Fatal("the typed constant ErrorInvalidParams was read as untyped")
	}
}

// A constant's doc comment travels with its value, and untyped string
// constants in the same package never join a named type's set.
func TestStringConstantsCarryDocs(t *testing.T) {
	typ := reflect.TypeFor[appwire.ErrorInfo]()
	constants := StringConstants(typ.PkgPath(), typ.Name())
	index := slices.IndexFunc(constants, func(c StringConstant) bool { return c.Value == string(appwire.ErrorInvalidHostField) })
	if index < 0 {
		t.Fatal("ErrorInvalidHostField missing from ErrorInfo constants")
	}
	if constants[index].Doc == "" {
		t.Fatal("ErrorInvalidHostField is documented in source but carries no doc")
	}
	for _, constant := range constants {
		if constant.Value == appwire.HostPlanOutcomePlanned {
			t.Fatalf("untyped constant value %q joined ErrorInfo", constant.Value)
		}
	}
}
