package testswap

import (
	"os"
	"os/exec"
	"testing"
)

const parallelProbeEnv = "EVENER_TESTSWAP_PARALLEL_PROBE"

func TestSwapRestoresTheVariableWhenTheTestEnds(t *testing.T) {
	current := "before"
	t.Run("swap", func(t *testing.T) {
		Swap(t, &current, "during")
		if current != "during" {
			t.Fatalf("variable inside the test = %q, want %q", current, "during")
		}
	})
	if current != "before" {
		t.Fatalf("variable after the test ended = %q, want %q", current, "before")
	}
}

// TestSwapFailsInsideAParallelTest re-executes the test binary because the
// refusal Go gives a parallel t.Setenv ends the test process.
func TestSwapFailsInsideAParallelTest(t *testing.T) {
	if os.Getenv(parallelProbeEnv) == "1" {
		var current int
		t.Run("parallel", func(t *testing.T) {
			t.Parallel()
			Swap(t, &current, 1)
		})
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSwapFailsInsideAParallelTest$")
	cmd.Env = append(os.Environ(), parallelProbeEnv+"=1")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("a parallel test calling Swap passed, want it to fail:\n%s", out)
	}
}
