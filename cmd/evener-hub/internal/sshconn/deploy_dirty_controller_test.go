package sshconn

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// Deployment follows the selected executable, never a listener's argv.
func TestDeployTargetUsesSelectedExecutable(t *testing.T) {
	for _, target := range []string{"", "/opt/selected/bin/evener"} {
		t.Run(target, func(t *testing.T) {
			host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: target}
			want := target
			type step struct {
				cmd string
				out string
			}
			var steps []step
			if target == "" {
				want = "/usr/local/bin/evener"
				steps = append(steps, step{"command -v evener || echo __sshconn_no_evener__", want + "\n"})
			} else {
				steps = append(steps, step{"test -d /opt/selected/bin", ""})
			}
			steps = append(steps, step{resolveDeployCommand(want), want + "\n"})
			idx := 0
			fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
				if idx >= len(steps) || sshRemoteCommand(argv) != steps[idx].cmd {
					return nil, fmt.Errorf("unexpected step %d: %s", idx, sshRemoteCommand(argv))
				}
				out := steps[idx].out
				idx++
				return []byte(out), nil
			}}
			m := newTestManager(t, testRegistry(t, host), fr, Options{})
			got, err := m.deployTarget(t.Context(), host, Preflight{OS: "linux", Arch: "amd64", Home: "/home/dev"})
			if err != nil || got != want || idx != len(steps) {
				t.Fatalf("target=%q want=%q err=%v commands=%d/%d", got, want, err, idx, len(steps))
			}
		})
	}
}

// TestBootstrapStartStillVerifiesAnUnverifiableBuild pins the deliberate
// exception the strict rule needs: a first-ever start has no predecessor process
// to exclude (bootstrapHub refuses to start while a listener holds the address),
// so an unstamped "dev" hub that answers with the expected version verifies even
// when its health body carries no started_at. Without the exception no headless
// host could ever be bootstrapped by an unstamped controller.
func TestBootstrapStartStillVerifiesAnUnverifiableBuild(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	launched := false
	fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
		joined := strings.Join(argv, " ")
		switch {
		case strings.HasSuffix(joined, "uname -s"):
			return []byte("Linux\n"), nil
		case strings.HasSuffix(joined, "uname -m"):
			return []byte("x86_64\n"), nil
		case strings.HasSuffix(joined, "id -u"):
			return []byte("1000\n"), nil
		case argv[len(argv)-1] == envProbeScript:
			return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
		case strings.Contains(joined, "launch-check"):
			return launchContract("dev"), nil
		case strings.Contains(joined, "evener_resolve"):
			return []byte("/opt/evener/bin/evener\n"), nil
		case strings.Contains(joined, "nohup"):
			launched = true
			return nil, nil
		default:
			return nil, fmt.Errorf("unexpected remote command: %v", argv)
		}
	}, startFn: goodStartFn(t)}
	ep := modelEndpoint(t, fr, "dev", "")
	ep.stopped = true
	innerRun := fr.runFn
	fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
		if classifyRemote(argv) == opRelaunch {
			launched = true
		}
		return innerRun(ctx, argv, stdin)
	}
	m := newTestManager(t, testRegistry(t, host), fr, Options{
		controllerVersionOverride: "dev",
		sleep:                     newStartupSleepRecorder(false).sleep,
	})

	ch, err := m.Ensure(context.Background(), "alpha")
	if err != nil {
		t.Fatalf("Ensure: %v (a first start has no predecessor to exclude)", err)
	}
	if ch == nil {
		t.Fatal("Ensure returned no channel for a bootstrapped host")
	}
	if !launched {
		t.Fatal("the hub was never started")
	}
	if got := len(fr.recordedStarts()); got != 1 {
		t.Fatalf("bridge Start calls = %d, want 1 (the host attached after the start verified)", got)
	}
}
