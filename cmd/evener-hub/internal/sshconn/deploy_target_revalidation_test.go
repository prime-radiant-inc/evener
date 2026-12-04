package sshconn

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/internal/remoteinstall"
	"primeradiant.com/evener/internal/testfs"
)

// The SSH boundary executes the actual generated POSIX shell in an owned home.
// PATH contains only named fixture tools, never the developer's evener.
type freshDeployEffects struct{ installers, pushes int }

func freshTargetShell(t *testing.T) (string, string, *fakeRunner, *freshDeployEffects) {
	t.Helper()
	home := testfs.CanonicalTempDir(t)
	tools := filepath.Join(home, "tools")
	if err := os.Mkdir(tools, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"uname", "id", "dirname", "readlink", "mkdir", "mktemp", "cat", "wc", "tr", "chmod", "mv", "rm"} {
		source, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(source, filepath.Join(tools, tool)); err != nil {
			t.Fatal(err)
		}
	}
	effects := &freshDeployEffects{}
	fr := &fakeRunner{runFn: func(ctx context.Context, argv []string, in io.Reader) ([]byte, error) {
		remote := sshRemoteCommand(argv)
		if in != nil {
			data, err := io.ReadAll(in)
			if err != nil {
				return nil, err
			}
			if bytes.Equal(data, remoteinstall.Script) {
				// Never run the network installer. Reaching this external side effect is
				// itself the failure in the appeared-target cases.
				effects.installers++
				return nil, errReplacementFixture
			}
			effects.pushes++
			in = bytes.NewReader(data)
		}
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", remote)
		cmd.Env = []string{"HOME=" + home, "PATH=" + tools, "XDG_CONFIG_HOME=", "XDG_STATE_HOME="}
		cmd.Dir = home
		cmd.Stdin = in
		return cmd.CombinedOutput()
	}}
	return home, tools, fr, effects
}

func TestFreshDeployDefaultAbsentPushSucceeds(t *testing.T) {
	home, _, fr, effects := freshTargetShell(t)
	host := hostreg.Host{Name: "alpha", SSH: "fixture.invalid"}
	data := []byte("new-push-bytes")
	m := newTestManager(t, testRegistry(t, host), fr, Options{BuildBinary: func(_ context.Context, _, _, out string) error { return os.WriteFile(out, data, 0700) }})
	facts, err := m.preflight(t.Context(), host)
	if err != nil || !facts.ExecutableMissing {
		t.Fatalf("preflight=%+v err=%v", facts, err)
	}
	target, err := m.deploySelected(t.Context(), host, facts, deployOpts{})
	expected := filepath.Join(home, ".local", "bin", "evener")
	after, readErr := os.ReadFile(expected)
	if err != nil || target != expected || readErr != nil || !bytes.Equal(after, data) || effects.installers != 0 || effects.pushes != 1 {
		t.Fatalf("target=%s err=%v read=%v installer=%d", target, err, readErr, effects.installers)
	}
}
