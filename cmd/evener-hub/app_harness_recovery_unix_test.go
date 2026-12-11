//go:build unix

package hub

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/testwait"
)

func TestHarnessStagingFailurePreservesManualInventory(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	logs := new(logCapture)
	h := &harnessAdmin{cfg: hubcore.WebConfig{Log: logs.logger()}}
	result, err := h.list(t.Context(), appwire.EmptyParams{})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "staging failure diagnostic", func() bool { return logs.len() > 0 })
	if record := logs.all()[0]; record.level != slog.LevelWarn || record.attrs["error"] == nil {
		t.Fatalf("unexpected staging diagnostic: %+v", record)
	}
	for _, e := range result.Entries {
		if e.ID == "fixture" && e.Manual && e.Registered && e.Installed {
			return
		}
	}
	t.Fatal("healthy manual profile unavailable")
}

func TestHarnessFirstInventoryRecoversAbandonedInstall(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, "harnesses", ".install-interrupted")
	if err := os.MkdirAll(filepath.Join(stage, "work"), 0700); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(stage)
	if err != nil {
		t.Fatal(err)
	}
	stat := st.Sys().(*syscall.Stat_t)
	lease := fmt.Sprintf("evener-acp-install-v1 %s %d %d\n", filepath.Base(stage), stat.Dev, stat.Ino)
	if err := os.WriteFile(filepath.Join(stage, ".evener-installer"), []byte(lease), 0600); err != nil {
		t.Fatal(err)
	}
	host := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{}))
	defer host.Close()
	client := dialHubRPCInitialized(t, host)
	defer client.Close()
	var result appwire.HarnessInventoryResponse
	if err := client.Request(t.Context(), "evener/harness/list", appwire.EmptyParams{}, &result); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "first inventory reclaims abandoned install", func() bool {
		_, err := os.Stat(stage)
		return os.IsNotExist(err)
	})
}
