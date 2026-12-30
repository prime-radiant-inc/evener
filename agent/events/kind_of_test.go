package events

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// Every sealed payload type is bound to exactly one EventKind, and no two
// payload types share a kind: emit derives the kind from the payload alone, so
// a shared or ambiguous binding would make the stream's kind lie.
func TestEveryPayloadTypeMapsToExactlyOneKind(t *testing.T) {
	typeByKind := map[string]string{}
	for _, declared := range declaredPayloadKinds(t) {
		if other, dup := typeByKind[declared.kind]; dup {
			t.Errorf("%s and %s both map to %s", other, declared.payload, declared.kind)
		}
		typeByKind[declared.kind] = declared.payload
	}
}

// payloadKind is one eventKind method: the payload type that implements it and
// the EventKind constant it returns.
type payloadKind struct{ payload, kind string }

// declaredPayloadKinds reads every eventKind method the package's production
// files declare, which is the sealed set of payloads wherever each one lives.
func declaredPayloadKinds(t testing.TB) []payloadKind {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("list the package: %v", err)
	}
	var kinds []payloadKind
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "eventKind" || fn.Recv == nil {
				continue
			}
			recv, ok := fn.Recv.List[0].Type.(*ast.Ident)
			if !ok {
				t.Fatalf("eventKind receiver is not a plain type name: %T", fn.Recv.List[0].Type)
			}
			if len(fn.Body.List) != 1 {
				t.Fatalf("%s.eventKind must be a single return of an EventKind constant", recv.Name)
			}
			ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
			if !ok || len(ret.Results) != 1 {
				t.Fatalf("%s.eventKind must be a single return of an EventKind constant", recv.Name)
			}
			kind, ok := ret.Results[0].(*ast.Ident)
			if !ok {
				t.Fatalf("%s.eventKind must return an EventKind constant", recv.Name)
			}
			kinds = append(kinds, payloadKind{payload: recv.Name, kind: kind.Name})
		}
	}
	if len(kinds) == 0 {
		t.Fatal("found no eventKind methods; the parser no longer matches how payloads are sealed")
	}
	return kinds
}
