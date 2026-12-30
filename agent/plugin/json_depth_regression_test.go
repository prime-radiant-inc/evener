package plugin

import (
	"strings"
	"testing"
)

// The manifest decoder inherits encoding/json's nesting limit of 10000: deeper
// arrays and objects are refused without a panic or stack overflow, while the
// same manifest with shallow nesting parses. The nesting sits in a field the
// manifest ignores, so nothing but its depth refuses it.
func TestParseManifestSurvivesDeepNesting(t *testing.T) {
	arrays := func(depth int) string { return strings.Repeat("[", depth) + strings.Repeat("]", depth) }
	objects := func(depth int) string { return strings.Repeat(`{"a":`, depth) + "1" + strings.Repeat("}", depth) }
	for name, nested := range map[string]func(int) string{"array": arrays, "object": objects} {
		t.Run(name, func(t *testing.T) {
			manifest := func(depth int) []byte {
				return []byte(`{"name":"deep","ignored":` + nested(depth) + `}`)
			}
			if _, err := ParseManifest(manifest(50)); err != nil {
				t.Fatalf("shallow nesting must parse: %v", err)
			}
			m, err := ParseManifest(manifest(100000))
			if err == nil {
				t.Fatal("a manifest nested past the limit parsed")
			}
			if !manifestIsZero(m) {
				t.Fatalf("rejected input did not return the zero Manifest: %#v", m)
			}
		})
	}
}
