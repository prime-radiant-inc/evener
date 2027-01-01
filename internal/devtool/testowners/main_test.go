package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func fixture(t *testing.T) string {
	t.Helper()
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "peer"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]string{
		"go.mod": "module example.org/unit\n\ngo 1.27.0\n",
		"api.go": `package unit
			type Unit struct { n int }
			func Public() Unit { return Unit{} }`,
		"method.go": `package unit
			func (Unit) secret() {}`,
		"other.go": `package unit
			type Other struct{}
			func (Other) secret() {}`,
		"peer/peer.go": `package peer
			func Public() {}`,
		"bridge_test.go": `package unit
			func Bridge() { second() }
			func unrelated() { Other{}.secret() }`,
		"cycle_test.go": `package unit
			func second() {
				x := Public()
				if x.n != 0 { Bridge() }
				x.secret()
			}`,
		"inside_test.go": `package unit
			import "testing"
			func TestRead(t *testing.T) {
				x := Public()
				x.n++
				Bridge()
			}`,
		"outside_test.go": `package unit_test
			import ("testing"; u "example.org/unit")
			func TestPublic(t *testing.T) { u.Public() }`,
		"peer_test.go": `package unit
			import ("testing"; "example.org/unit/peer")
			func BenchmarkPeer(b *testing.B) { Public := peer.Public; Public() }`,
		"tagged_test.go": `//go:build evenerfuzz
// +build evenerfuzz

package unit_test
import ("testing"; "example.org/unit")
func FuzzBridge(f *testing.F) { unit.Bridge() }`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestInventoryDependencies(t *testing.T) {
	records, err := inventory(fixture(t), "")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, r := range records {
		files = append(files, r.File+":"+r.Kind)
		switch r.File {
		case "inside_test.go":
			if !maps.Equal(r.Direct, map[string]string{"api.go": "private"}) ||
				!maps.Equal(r.ViaHelpers, map[string]string{"api.go": "private", "method.go": "private"}) ||
				!slices.Equal(r.Helpers, []string{"bridge_test.go", "cycle_test.go"}) || r.Scope != "multiple-files" {
				t.Errorf("direct and cyclic helper references: %+v", r)
			}
		case "outside_test.go":
			if !r.External || r.Package != "unit_test" || r.Scope != "single-file-candidate" ||
				!maps.Equal(r.Direct, map[string]string{"api.go": "exported"}) || len(r.ViaHelpers) != 0 {
				t.Errorf("external reference: %+v", r)
			}
		case "peer_test.go":
			if r.Scope != "no-local-production" || len(r.Direct)+len(r.ViaHelpers) != 0 ||
				!slices.Equal(r.Imports, []string{"example.org/unit/peer", "testing"}) {
				t.Errorf("shadow and imported reference: %+v", r)
			}
		}
	}
	want := []string{"api.go:production", "bridge_test.go:helper", "cycle_test.go:helper", "inside_test.go:test",
		"method.go:production", "other.go:production", "outside_test.go:test", "peer_test.go:test", "tagged_test.go:excluded"}
	if !slices.Equal(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
}

func TestInventoryBuildConstraints(t *testing.T) {
	dir := fixture(t)
	for tags, kind := range map[string]string{"": "excluded", "evenerfuzz": "test"} {
		records, err := inventory(dir, tags)
		if err != nil {
			t.Fatal(err)
		}
		if len(records) != 9 {
			t.Fatalf("tags %q: got %d files", tags, len(records))
		}
		r := records[len(records)-1]
		if r.File != "tagged_test.go" || r.Package != "unit_test" || r.Kind != kind ||
			!slices.Equal(r.Build, []string{"//go:build evenerfuzz", "// +build evenerfuzz"}) {
			t.Errorf("tags %q: %+v", tags, r)
		}
		if tags != "" && (!r.External || len(r.Direct) != 0 ||
			!maps.Equal(r.ViaHelpers, map[string]string{"api.go": "private", "method.go": "private"})) {
			t.Errorf("external test through exported helper: %+v", r)
		}
	}
}

func TestInventoryTypeError(t *testing.T) {
	dir := fixture(t)
	if err := os.WriteFile(filepath.Join(dir, "broken_test.go"), []byte("package unit\nvar _ = missing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if records, err := inventory(dir, ""); err == nil || len(records) != 0 {
		t.Fatalf("got partial inventory %v, err = %v", records, err)
	}
}
