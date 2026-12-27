package frontmatter

import (
	"testing"

	"primeradiant.com/evener/fuzz/edgeseeds"
)

// The frontmatter decoder inherits gopkg.in/yaml.v3's denial-of-service limits:
// an alias-expansion bomb and nestings past the maximum depth are refused, with
// no panic, hang or memory blowup, while the same shapes inside the limits
// decode.
func TestParseInheritsYAMLDoSLimits(t *testing.T) {
	for _, tc := range edgeseeds.YAMLDoS() {
		t.Run(tc.Name, func(t *testing.T) {
			if _, err := Parse("---\n" + string(tc.Within) + "\n---\nbody\n"); err != nil {
				t.Fatalf("the same shape inside the limit must decode: %v", err)
			}
			doc, err := Parse("---\n" + string(tc.YAML) + "\n---\nbody\n")
			if err == nil {
				t.Fatal("a document past the limit decoded")
			}
			if doc.Meta != nil || doc.Body != "" {
				t.Fatalf("rejected input did not return the zero Document: %#v", doc)
			}
		})
	}
}
