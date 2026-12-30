package loopbackguard

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"testing"
)

func TestOptedInNeedsAnExplicitSwitch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		environ []string
		want    bool
	}{
		{"nothing set", nil, false},
		{"live tests", []string{"PATH=/bin", "EVENER_LIVE_TESTS=1"}, true},
		{"live tests turned off", []string{"EVENER_LIVE_TESTS=0"}, false},
		{"one end-to-end switch", []string{"EVENER_VOICE_RELAY_E2E=1"}, true},
		{"an end-to-end setting that is not a switch", []string{"EVENER_SSH_E2E_HOST=1"}, false},
		{"a provider key alone", []string{"OPENAI_API_KEY=1"}, false},
	} {
		if got := OptedIn(tc.environ); got != tc.want {
			t.Errorf("%s: OptedIn = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestGuardRefusesAndRecordsOtherHosts(t *testing.T) {
	g := &guard{}
	for _, addr := range []string{"gw.example.com:443", "203.0.113.7:80", "[2001:db8::1]:443"} {
		if _, err := g.dial(context.Background(), "tcp", addr); !errors.Is(err, errNonLoopbackDial) {
			t.Errorf("dial %s: err = %v, want the guard's refusal", addr, err)
		}
	}
	if got := g.addresses(); len(got) != 3 {
		t.Fatalf("recorded %v, want all three refused addresses", got)
	}
	// A loopback address passes the guard (nothing listens on port 1, so the
	// dial itself fails, but not with the guard's error).
	if _, err := g.dial(context.Background(), "tcp", "127.0.0.1:1"); errors.Is(err, errNonLoopbackDial) {
		t.Fatalf("loopback refused: %v", err)
	}
	if len(g.addresses()) != 3 {
		t.Fatal("a loopback dial must not be recorded")
	}
}

// TestForTestsFailsARunThatReachedOut re-executes this binary, because the
// guard changes the whole process's default transport. The proxy setting is one
// a developer or a CI host may export: it must not carry a request past the
// guard.
func TestForTestsFailsARunThatReachedOut(t *testing.T) {
	if target := os.Getenv("LOOPBACKGUARD_TEST_TARGET"); target != "" {
		report := ForTests()
		if resp, err := http.Get(target); err == nil {
			_ = resp.Body.Close()
		}
		os.Exit(report(0))
	}
	for _, tc := range []struct {
		target string
		want   int
	}{
		{"http://203.0.113.7/", 1},
		{"http://127.0.0.1:1/", 0},
	} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestForTestsFailsARunThatReachedOut$")
		cmd.Env = []string{"LOOPBACKGUARD_TEST_TARGET=" + tc.target, "HTTP_PROXY=http://127.0.0.1:1"}
		if err := cmd.Run(); cmd.ProcessState == nil {
			t.Fatal(err)
		}
		if got := cmd.ProcessState.ExitCode(); got != tc.want {
			t.Errorf("a run that asked for %s exits %d, want %d", tc.target, got, tc.want)
		}
	}
}
