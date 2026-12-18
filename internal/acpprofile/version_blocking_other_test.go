//go:build !linux && !darwin

package acpprofile

import "testing"

// blockingProbeBody has no portable equivalent here: the shell fixtures these
// tests run are unix programs, so the timeout leg skips instead of depending
// on an ambient sleep binary.
func blockingProbeBody(t *testing.T) string {
	t.Helper()
	t.Skip("blocking probe body needs a unix host")
	return ""
}
