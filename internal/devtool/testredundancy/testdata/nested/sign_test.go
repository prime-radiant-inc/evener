package calc

import "testing"

// TestSign has a nested failing path when Sign(0) is wrong.
func TestSign(t *testing.T) {
	t.Run("input", func(t *testing.T) {
		t.Run("zero", func(t *testing.T) {
			if Sign(0) != 0 {
				t.Fatal("Sign(0)")
			}
		})
	})
}

// TestSignChild is a near-prefix top-level test with its own subtest.
func TestSignChild(t *testing.T) {
	t.Run("near", func(t *testing.T) {
		if Sign(0) != 0 {
			t.Fatal("Sign(0)")
		}
	})
}
