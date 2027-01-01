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
