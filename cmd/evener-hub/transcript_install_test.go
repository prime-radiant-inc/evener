//go:build (linux && amd64) || (darwin && arm64)

package hub

import (
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/internal/selfupdate"
	"primeradiant.com/evener/internal/testswap"
)

func TestTranscriptInstall(t *testing.T) {
	if flag.Arg(0) == "transcript-install" {
		testTranscriptInstallChild(t, flag.Arg(1))
		return
	}
	root := t.TempDir()
	entry := filepath.Join(root, "bin", "evener")
	installed := filepath.Join(root, "share", "evener", "bin", "evener")
	checkout := filepath.Join(root, "checkout", "evener")
	data, err := os.ReadFile(currentExecutable())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{entry, installed, checkout} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{installed, checkout} {
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(path, mode string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), path, "-test.run=^TestTranscriptInstall$", "--", "transcript-install", mode)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", mode, err, out)
		}
	}
	if err := os.Symlink(checkout, entry); err != nil {
		t.Fatal(err)
	}
	run(entry, "checkout")
	run(installed, "incomplete")
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(installed, entry); err != nil {
		t.Fatal(err)
	}
	run(installed, "direct")
	run(entry, "linked")
}

func testTranscriptInstallChild(t *testing.T, mode string) {
	// Capture the real launch paths and digest, then exit before loading config.
	if err := runMain([]string{"--help"}, io.Discard, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	if errHubLaunchEntrypoint != nil || hubLaunchBinarySHA256 == "" {
		t.Fatalf("missing launch evidence: %v", errHubLaunchEntrypoint)
	}
	testswap.Swap(t, &buildinfo.Channel, "release")
	testswap.Swap(t, &buildinfo.GitSHA, "abc1234")
	testswap.Swap(t, &buildinfo.GitDirty, "false")
	spawner := &HubSpawner{EvenerBinary: resolveEvenerBinaryPath("", currentExecutable(), exec.LookPath)}
	web := &WebServer{}
	web.cfg.Spawner = spawner
	want := mode == "linked" || mode == "direct"
	if got := transcriptInstallReady(web); got != want {
		t.Fatalf("%s: ready = %v, want %v", mode, got, want)
	}
	if mode != "linked" {
		return
	}
	t.Run("missing metadata lock", testTranscriptCatchupMissingMetadataLock)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(root, "checkout", "evener")
	for _, tc := range []struct {
		channel, sha, dirty, binary string
		want                        bool
	}{
		{"snapshot", "1234abc", "false", hubLaunchEntrypoint, true},
		{"release", "1234abc", "", hubLaunchEntrypoint, true},
		{"dev", "1234abc", "false", hubLaunchEntrypoint, false},
		{"release", "", "false", hubLaunchEntrypoint, false},
		{"release", "unknown", "false", hubLaunchEntrypoint, false},
		{"release", "1234abc", "true", hubLaunchEntrypoint, false},
		{"release", "1234abc", "false", checkout, false},
		{"release", "1234abc", "false", "evener", false},
		{"release", "1234abc", "false", "", false},
	} {
		t.Run(tc.channel, func(t *testing.T) {
			testswap.Swap(t, &buildinfo.Channel, tc.channel)
			testswap.Swap(t, &buildinfo.GitSHA, tc.sha)
			testswap.Swap(t, &buildinfo.GitDirty, tc.dirty)
			testswap.Swap(t, &spawner.EvenerBinary, tc.binary)
			if got := transcriptInstallReady(web); got != tc.want {
				t.Fatalf("%+v: ready = %v", tc, got)
			}
		})
	}
	t.Run("missing launch pin", func(t *testing.T) {
		testswap.Swap(t, &hubLaunchBinarySHA256, "")
		if transcriptInstallReady(web) {
			t.Fatal("accepted an unpinned launch")
		}
	})
	share := filepath.Join(root, "share", "evener", "bin")
	if _, err := os.Lstat(filepath.Join(share, ".install.lock")); !os.IsNotExist(err) {
		t.Fatalf("lock before first update: %v", err)
	}
	release, err := selfupdate.AcquireInstallLockForVerify(t.Context(), share)
	if err != nil {
		t.Fatal(err)
	}
	busy := transcriptInstallReady(web)
	release()
	if busy || !transcriptInstallReady(web) {
		t.Fatal("installation readiness did not track updater exclusion")
	}
	// Even the same bytes and version at the same path need a fresh launch.
	if err := os.Rename(checkout, filepath.Join(share, "evener")); err != nil {
		t.Fatal(err)
	}
	if transcriptInstallReady(web) {
		t.Fatal("accepted a replaced running image")
	}
}
