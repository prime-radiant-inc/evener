package agent

import (
	"testing"
)

// TestPtrString covers ptrString (line 210).
func TestPtrString(t *testing.T) {
	t.Parallel()
	s := "hello"
	p := new(s)
	if p == nil || *p != s {
		t.Fatalf("ptrString(%q) = %v, want pointer to %q", s, p, s)
	}
}
