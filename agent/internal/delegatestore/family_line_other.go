//go:build !linux && !darwin

package delegatestore

// Unsupported platforms use best-effort heap scratch without prompt release.
func newFamilyLine(size int) ([]byte, error) { return make([]byte, size), nil }

func releaseFamilyLine([]byte) error { return nil }
