package delegatestore

import "testing"

// ---------------------------------------------------------------------------
// Descriptor.RestoreFrozenSkillBodies
// ---------------------------------------------------------------------------

func TestRestoreFrozenSkillBodiesEmptyNamesEmptyBodies(t *testing.T) {
	t.Parallel()
	bodies, err := (Descriptor{}).RestoreFrozenSkillBodies()
	if err != nil || bodies != nil {
		t.Fatalf("expected nil/nil for empty input")
	}
}

func TestRestoreFrozenSkillBodiesNamesWithBodiesMismatch(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{FrozenSkillBodies: []string{"body1"}}
	_, err := descriptor.RestoreFrozenSkillBodies()
	if err == nil {
		t.Fatalf("expected error for bodies without names")
	}
}

func TestRestoreFrozenSkillBodiesNamesWithoutBodies(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{FrozenSkillNames: []string{"skill1"}}
	_, err := descriptor.RestoreFrozenSkillBodies()
	if err == nil {
		t.Fatalf("expected error for names without bodies")
	}
}

func TestRestoreFrozenSkillBodiesCountMismatch(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1", "s2"},
		FrozenSkillBodies: []string{"body1"},
	}
	_, err := descriptor.RestoreFrozenSkillBodies()
	if err == nil {
		t.Fatalf("expected error for count mismatch")
	}
}

func TestRestoreFrozenSkillBodiesEmptyBody(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1"},
		FrozenSkillBodies: []string{"  "},
	}
	_, err := descriptor.RestoreFrozenSkillBodies()
	if err == nil {
		t.Fatalf("expected error for empty body")
	}
}

func TestRestoreFrozenSkillBodiesValid(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1", "s2"},
		FrozenSkillBodies: []string{"body1", "body2"},
	}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(bodies) != 2 || bodies[0] != "body1" || bodies[1] != "body2" {
		t.Fatalf("bodies = %v", bodies)
	}
}

func TestRestoreFrozenSkillBodiesPreservesSavedBytes(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1", "s2"},
		FrozenSkillBodies: []string{"  body1\n", "body2  "},
	}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(bodies) != 2 || bodies[0] != "  body1\n" || bodies[1] != "body2  " {
		t.Fatalf("bodies = %q, want saved bytes unchanged", bodies)
	}
}

func TestRestoreFrozenSkillBodiesReturnedSliceCannotMutateDescriptor(t *testing.T) {
	t.Parallel()
	const savedBody = "body1"
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1"},
		FrozenSkillBodies: []string{savedBody},
	}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bodies[0] = "mutated"
	if descriptor.FrozenSkillBodies[0] != savedBody {
		t.Fatalf("returned slice mutation changed descriptor body: %q", descriptor.FrozenSkillBodies[0])
	}
}

// TestCovRestoreFrozenSkillBodies covers Descriptor.RestoreFrozenSkillBodies.
func TestCovRestoreFrozenSkillBodies(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{}
	// Both empty — nil, no error.
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil || bodies != nil {
		t.Fatalf("both empty: bodies=%v err=%v", bodies, err)
	}

	// Names empty but bodies present — error.
	descriptor = Descriptor{FrozenSkillBodies: []string{"body1"}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err == nil || bodies != nil {
		t.Fatalf("bodies without names: bodies=%v err=%v", bodies, err)
	}

	// Names present but bodies empty — error.
	descriptor = Descriptor{FrozenSkillNames: []string{"skill1"}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err == nil || bodies != nil {
		t.Fatalf("names without bodies: bodies=%v err=%v", bodies, err)
	}

	// Mismatched lengths — error.
	descriptor = Descriptor{FrozenSkillNames: []string{"s1"}, FrozenSkillBodies: []string{"b1", "b2"}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err == nil || bodies != nil {
		t.Fatalf("mismatched lengths: bodies=%v err=%v", bodies, err)
	}

	// Empty body — error.
	descriptor = Descriptor{FrozenSkillNames: []string{"s1"}, FrozenSkillBodies: []string{"  "}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err == nil || bodies != nil {
		t.Fatalf("empty body: bodies=%v err=%v", bodies, err)
	}

	// Valid.
	descriptor = Descriptor{FrozenSkillNames: []string{"s1", "s2"}, FrozenSkillBodies: []string{"body1", "body2"}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err != nil || len(bodies) != 2 || bodies[0] != "body1" || bodies[1] != "body2" {
		t.Fatalf("valid: bodies=%v err=%v", bodies, err)
	}
}

func TestS5Cov_RestoreFrozenSkillBodies(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{}
	// No names, no bodies → (nil, nil).
	if bodies, err := descriptor.RestoreFrozenSkillBodies(); err != nil || bodies != nil {
		t.Errorf("empty → %v, %v", bodies, err)
	}
	// Names without bodies → error.
	descriptor = Descriptor{FrozenSkillNames: []string{"tdd"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("names without bodies should error")
	}
	// Bodies without names → error.
	descriptor = Descriptor{FrozenSkillBodies: []string{"body"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("bodies without names should error")
	}
	// Count mismatch → error.
	descriptor = Descriptor{FrozenSkillNames: []string{"a", "b"}, FrozenSkillBodies: []string{"body"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("count mismatch should error")
	}
	// A blank body → error.
	descriptor = Descriptor{FrozenSkillNames: []string{"a"}, FrozenSkillBodies: []string{"  "}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("blank body should error")
	}
	// Success.
	descriptor = Descriptor{FrozenSkillNames: []string{"a", "b"}, FrozenSkillBodies: []string{"ba", "bb"}}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil || len(bodies) != 2 {
		t.Errorf("success case failed: %v %v", bodies, err)
	}
}
