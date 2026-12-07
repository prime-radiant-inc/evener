//go:build linux || darwin

package hub

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/testwait"
)

func TestHarnessActionSharesBusyOperationAcrossConnections(t *testing.T) {
	acpTestHost(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), nil, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	// Hold the same file lock a second registry editor takes. An enable must
	// remain in progress even if the requesting connection is gone.
	lock, err := os.Create(filepath.Join(root, "acp-harnesses-managed.toml.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{}))
	defer hub.Close()
	request := func() appwire.HarnessOperation {
		c := dialHubRPCInitialized(t, hub)
		defer c.Close()
		var r appwire.HarnessActionResponse
		if err := c.Request(t.Context(), "evener/harness/action", map[string]string{"id": "opencode", "action": "enable"}, &r); err != nil {
			t.Fatal(err)
		}
		return r.Operation
	}
	first := request()
	second := request()
	if first.ID == "" || first.ID != second.ID || second.Stage == "complete" {
		t.Fatalf("duplicate operation: %+v / %+v", first, second)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	c := dialHubRPCInitialized(t, hub)
	defer c.Close()
	testwait.Until(t, "registry operation completion", func() bool {
		var r appwire.HarnessInventoryResponse
		if err := c.Request(t.Context(), "evener/harness/list", appwire.EmptyParams{}, &r); err != nil {
			return false
		}
		for _, e := range r.Entries {
			if e.ID == "opencode" {
				return e.Registered && e.Operation != nil && e.Operation.Stage == "complete" && e.Operation.ID == first.ID
			}
		}
		return false
	})
}
