package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// TestPushVerifiesByteCount pins the round-ten Medium that the push had
// no integrity check: ssh reports a truncated stream as a successful EOF, so
// `cat > "$tmp"` exits 0 on a partial transfer and the mv would install a
// truncated binary over a working one. The remote command must compare the
// streamed temp file's size to the staged file's size before the mv.
func TestPushVerifiesByteCount(t *testing.T) {
	const staged = "staged-binary" // 13 bytes
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	f := newPushDeployHost(t, host, Options{
		BuildBinary: func(_ context.Context, _, _, out string) error {
			return os.WriteFile(out, []byte(staged), 0o755)
		},
	})

	if _, err := f.m.deploy(context.Background(), host, Preflight{OS: "linux", Arch: "amd64"}, nil, nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	pushJoined := f.pushCommand()
	wantCheck := `[ "$v" = ` + strconv.Itoa(len(staged)) + " ]"
	if !strings.Contains(pushJoined, wantCheck) {
		t.Fatalf("push does not verify the streamed byte count: %q (want %q)", pushJoined, wantCheck)
	}
	if !strings.Contains(pushJoined, "wc -c") {
		t.Fatalf("push does not measure the streamed file: %q", pushJoined)
	}
	idxCheck := strings.Index(pushJoined, wantCheck)
	idxMv := strings.Index(pushJoined, "mv ")
	if idxCheck < 0 || idxMv < 0 || idxCheck > idxMv {
		t.Fatalf("byte-count check must run before the mv: %q", pushJoined)
	}
}

// TestPreflightDiscoversInstallerDefault pins the first half of the
// round-ten Medium: preflight probed only the literal `evener`, so a host whose
// binary lives at the installer default ~/.local/bin/evener (off the
// non-interactive PATH) reported an unknown launch contract and was re-deployed
// on every reconnect. Preflight must fall back to the same default deployTarget
// uses and read the matching contract.
func TestPreflightDiscoversInstallerDefault(t *testing.T) {
	const resolved = "/home/dev/.local/bin/evener"
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example"} // no evener_path
	fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
		switch classifyRemote(argv) {
		case opUnameKernel:
			return []byte("Linux\n"), nil
		case opUnameArch:
			return []byte("x86_64\n"), nil
		case opEnvironment:
			return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
		case opUserID:
			return []byte("1000\n"), nil
		case opLaunchCheck:
			switch launchCheckTarget(argv) {
			case resolved:
				return launchContract("newsha"), nil
			case "evener":
				// No evener on the non-interactive PATH.
				return []byte("sh: 1: evener: not found\n"), exitStatus(t, 127)
			}
			return nil, fmt.Errorf("unexpected launch-check target: %v", argv)
		case opPresenceProbe:
			// The dedicated executable probe: absent.
			return nil, exitStatus(t, 1)
		case opDefaultInstall:
			return []byte(resolved + "\n"), nil
		default:
			return nil, fmt.Errorf("unexpected remote command: %v", argv)
		}
	}}
	m := newTestManager(t, testRegistry(t, host), fr, Options{BuildBinary: writeStageBinary})

	pf, err := m.preflight(context.Background(), host)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if !pf.LaunchCheckKnown || pf.Version != "newsha" {
		t.Fatalf("preflight did not read the installer-default binary's contract: %+v", pf)
	}
	if got := m.resolvedTarget("alpha"); got != resolved {
		t.Fatalf("preflight did not record the discovered target: got %q, want %q", got, resolved)
	}
}

// TestResolvedTargetAvoidsRedeploy pins the second half of the round-ten
// Medium: the resolved target was recorded only in a local host copy, so the
// next attempt started from the original registry host with an empty
// EvenerPath, failed preflight again, and re-ran a full cross-compile deploy.
// Two attempts must build once.
func TestResolvedTargetAvoidsRedeploy(t *testing.T) {
	const resolved = "/home/dev/.local/bin/evener"
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example"} // no evener_path
	installed := false
	builds := 0
	f := newPushDeployHost(t, host, Options{
		controllerVersionOverride: "newsha",
		sleep:                     func(context.Context, time.Duration) error { return nil },
		BuildBinary: func(_ context.Context, _, _, out string) error {
			builds++
			return os.WriteFile(out, []byte("staged-binary"), 0o755)
		},
	})
	f.answer(opDefaultInstall, func([]string) ([]byte, error) { return nil, nil }) // no installer-default binary
	f.answer(opUnameKernel, func([]string) ([]byte, error) { return []byte("Linux\n"), nil })
	f.answer(opUnameArch, func([]string) ([]byte, error) { return []byte("x86_64\n"), nil })
	f.answer(opEnvironment, func([]string) ([]byte, error) {
		return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
	})
	f.answer(opUserID, func([]string) ([]byte, error) { return []byte("1000\n"), nil })
	f.answer(opLaunchCheck, func(argv []string) ([]byte, error) {
		switch launchCheckTarget(argv) {
		case resolved:
			if !installed {
				return nil, exitStatus(t, 127)
			}
			return launchContract("newsha"), nil
		case "evener":
			return []byte("sh: 1: evener: not found\n"), exitStatus(t, 127)
		}
		return nil, fmt.Errorf("unexpected launch-check target: %v", argv)
	})
	f.answer(opPresenceProbe, func(argv []string) ([]byte, error) {
		if strings.Contains(strings.Join(argv, " "), executableProbeRemote("evener")) {
			// The dedicated executable probe: absent.
			return nil, exitStatus(t, 1)
		}
		if !installed {
			return nil, exitStatus(t, 1)
		}
		return nil, nil
	})
	f.answer(opCommandLookup, func([]string) ([]byte, error) { return []byte(evenerPathMissingMarker + "\n"), nil })
	f.answer(opMakeDir, func([]string) ([]byte, error) { return nil, nil })
	f.answer(opResolveExec, func(argv []string) ([]byte, error) {
		if installed && resolveTarget(argv) == resolved {
			return []byte(resolved + "\n"), nil
		}
		if resolveTarget(argv) == resolved {
			return nil, nil
		}
		return nil, exitStatus(t, 1)
	})
	f.answer(opCreateTarget, func([]string) ([]byte, error) { return []byte(resolved + "\n"), nil })
	f.answer(opBinaryInstall, func([]string) ([]byte, error) { installed = true; return nil, nil })
	f.fr.startFn = goodStartFn(t)
	ep := modelEndpoint(t, f.fr, "newsha", "")
	ep.stopped = true
	m := f.m
	testDeployRecorder(t, m)
	testRestartRecorder(t, m)

	// Two attempts from the SAME original host (empty EvenerPath), exactly as a
	// reconnect starts from the registry host rather than the last attempt's copy.
	for i := range 2 {
		ch, err := m.ensureOnce(context.Background(), host, true)
		if err != nil {
			t.Fatalf("ensureOnce #%d: %v", i+1, err)
		}
		if ch != nil {
			_ = ch.Close()
		}
	}
	if builds != 1 {
		t.Fatalf("cross-compile build ran %d times across two attempts, want 1 (the resolved target must persist)", builds)
	}
	if !installed {
		t.Fatal("the first attempt never installed the binary")
	}
}

// TestCreateTargetErrorSurfaced pins the round-ten Low that
// resolveDeployOrCreateTarget discarded the create command's error and returned
// the original resolve error, so a missing parent directory or permission
// refusal surfaced as "does not resolve to a real file" with no create
// diagnostic.
func TestCreateTargetErrorSurfaced(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	f := newPushDeployHost(t, host, Options{})
	f.answer(opResolveExec, func([]string) ([]byte, error) { return nil, exitStatus(t, 1) })
	f.answer(opCreateTarget, func([]string) ([]byte, error) {
		return []byte("mkdir: cannot create directory '/opt/evener/bin': Permission denied\n"), exitStatus(t, 1)
	})

	_, err := f.m.resolveDeployOrCreateTarget(context.Background(), host, "/opt/evener/bin/evener")
	if !errors.Is(err, ErrDeploy) {
		t.Fatalf("err = %v, want ErrDeploy", err)
	}
	if !strings.Contains(err.Error(), "create install target") {
		t.Fatalf("error does not name the create attempt: %v", err)
	}
	if !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("error discards the create command's output: %v", err)
	}
}
