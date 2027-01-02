//go:build linux || (darwin && arm64)

package hub

import (
	"io"
	"os"
	"os/exec"
	"testing"

	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/rendezvous"
)

func mixedInstalledHub(t *testing.T, root, glob string) *WebServer {
	t.Helper()
	if err := os.Symlink("../share/evener/bin/evener", "bin/evener"); err != nil {
		t.Fatal(err)
	}
	if err := runMain([]string{"--help"}, io.Discard, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	testswap.Swap(t, &buildinfo.Channel, "release")
	testswap.Swap(t, &buildinfo.GitSHA, "abc1234")
	testswap.Swap(t, &buildinfo.GitDirty, "false")
	runDir, err := rendezvous.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := rendezvous.EnsureDir(runDir); err != nil {
		t.Fatal(err)
	}
	locks, err := hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	deletions, err := hubcore.NewDeletionStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return &WebServer{cfg: hubcore.WebConfig{
		HubStateRoot: root, RunDir: runDir, Past: newRebuiltPastIndex(t, glob),
		Roster: hubcore.NewRoster(runDir, &hubcore.StatusProber{}), ResumeLocks: locks, DeletionStore: deletions,
		Spawner: &HubSpawner{EvenerBinary: resolveEvenerBinaryPath("", currentExecutable(), exec.LookPath), RunDir: runDir},
	}}
}
