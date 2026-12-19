package launchconfig

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
)

func admitWithGlobalLayer(t *testing.T, body string) error {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "launch.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := AdmitACPLaunch(root, t.TempDir())
	return err
}

func TestAdmitACPLaunchSandboxRefusalIsRecognizableAndKeepsItsWireError(t *testing.T) {
	err := admitWithGlobalLayer(t, "sandbox='restricted'\n")
	if !errors.Is(err, ErrACPSandboxRequired) {
		t.Fatalf("sandbox refusal = %v, want ErrACPSandboxRequired", err)
	}
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("sandbox refusal wire = %+v ok=%t, want invalid params", wire, ok)
	}
}

func TestAdmitACPLaunchResolveFailureIsNotASandboxRefusal(t *testing.T) {
	err := admitWithGlobalLayer(t, "sandbox = [\n")
	if err == nil || errors.Is(err, ErrACPSandboxRequired) {
		t.Fatalf("malformed launch config = %v, want a non-sandbox error", err)
	}
}
