// Package testswap changes package variables for the duration of a test.
//
// Swap saves a variable's current value, sets the variable to a new value,
// and restores the saved value when the test ends. It calls t.Setenv on a
// private environment name before touching the variable: Go refuses t.Setenv
// in a parallel test or a test with a parallel ancestor, so a misuse fails at
// once instead of racing.
package testswap

import (
	"os"
	"testing"
)

// guardEnv is the private environment variable Swap passes to t.Setenv with
// the value the environment already holds for it, so it changes nothing
// visible while t.Setenv rejects a parallel test.
const guardEnv = "EVENER_TESTSWAP_GUARD"

// Swap saves *target's current value, sets *target to value, and restores the
// saved value when t ends. Calling it from a parallel test fails at once.
func Swap[T any](t testing.TB, target *T, value T) {
	t.Helper()
	t.Setenv(guardEnv, os.Getenv(guardEnv))
	saved := *target
	*target = value
	t.Cleanup(func() { *target = saved })
}
