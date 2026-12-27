package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
)

// The hub passes its resolved state root to each spawned session. Every
// sandboxed mode must mask it even when it lives outside the XDG state home,
// because the hub capability token lives there.
func TestHubStateRootIsMaskedWhereverItLives(t *testing.T) {
	stateRoot := canonicalTempDir(t)
	token := filepath.Join(stateRoot, "auth-token")
	if err := os.WriteFile(token, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	authDir := filepath.Join(stateRoot, "auth")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(stateRoot, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cwd := mainRepo(t)
	host := bwrapHost()
	host.EvenerSecretPaths = userdirs.StateCredentialPaths(stateRoot)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, cwd)
		if rp.FileToolCanRead(token) || !rp.Masks(token) || !rp.MasksWrite(token) {
			t.Errorf("%v: the hub token must be masked for file tools and spawned processes: read=%v masked=%v writeMasked=%v",
				mode, rp.FileToolCanRead(token), rp.Masks(token), rp.MasksWrite(token))
		}
		args := buildBwrapArgv(rp, SessionDirs{}, cwd)
		if !hasSeq(args, "--ro-bind", "/dev/null", token) {
			t.Errorf("%v: bwrap must mask the exact hub token path: %v", mode, args)
		}
		if !hasSeq(args, "--tmpfs", authDir) || !hasSeq(args, "--tmpfs", runDir) {
			t.Errorf("%v: bwrap must mask the hub auth and run directories: %v", mode, args)
		}
	}
}

func TestProbeFindsHubStateRoot(t *testing.T) {
	t.Parallel()
	assertProbedSecret(t, map[string]string{"EVENER_HUB_STATE_ROOT": "/var/lib/evener/state/evener"}, "/var/lib/evener/state/evener/auth-token")
}
