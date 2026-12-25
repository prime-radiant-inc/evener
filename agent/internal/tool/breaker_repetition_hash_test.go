package tool

import "testing"

// TestRepetitionHashDistinguishesByteIdenticalBodies is the property the streak
// depends on, asserted directly so a hash change cannot silently make every body
// look equal: identical input hashes identically, one differing byte does not.
func TestRepetitionHashDistinguishesByteIdenticalBodies(t *testing.T) {
	a := hashResultBody("some tool output")
	if a != hashResultBody("some tool output") {
		t.Fatal("identical bodies hashed differently, so repetition would never be detected")
	}
	for _, other := range []string{
		"",
		"some tool outpu",
		"some tool output ",
		"Some tool output",
		"some tool output\n",
	} {
		if hashResultBody(other) == a {
			t.Fatalf("a body differing only as %q hashed the same, so distinct results would read as repetition", other)
		}
	}
}
