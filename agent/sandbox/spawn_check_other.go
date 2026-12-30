//go:build !linux && !darwin

package sandbox

// checkSpawn has nothing to check where no backend can enforce a policy.
func (w *Wrapper) checkSpawn([]string) error { return nil }
