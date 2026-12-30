package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpgradeSubcommandInstallsSnapshot(t *testing.T) {
	archive := testReleaseArchive(t, "evener_linux_amd64")
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "checksums.txt") {
			sum := sha256.Sum256(archive)
			_, _ = fmt.Fprintf(w, "%x  evener_linux_amd64.tar.gz\n", sum)
			return
		}
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)

	prefix := filepath.Join(t.TempDir(), ".local")
	var stdout, stderr bytes.Buffer
	handled, label, err := dispatchCLICommand([]string{
		"upgrade",
		"--repo-url", server.URL,
		"--prefix", prefix,
		"--goos", "linux",
		"--goarch", "amd64",
		"snapshot",
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("dispatchCLICommand: %v\nstderr:\n%s", err, stderr.String())
	}
	if !handled {
		t.Fatal("dispatchCLICommand handled=false, want true")
	}
	if label != "evener upgrade" {
		t.Fatalf("label=%q, want evener upgrade", label)
	}
	if want := "/releases/download/snapshot/evener_linux_amd64.tar.gz"; gotPath != want {
		t.Fatalf("download path = %q, want %q", gotPath, want)
	}

	if stdout.Len() == 0 {
		t.Fatal("stdout is empty, want the upgrade reported there")
	}

	installed := filepath.Join(prefix, "share", "evener", "bin", "evener")
	data, err := os.ReadFile(installed)
	if err != nil {
		t.Fatalf("read installed evener binary: %v", err)
	}
	if !strings.Contains(string(data), "archive evener") {
		t.Fatalf("installed evener content = %q, want archive evener", string(data))
	}

	link := filepath.Join(prefix, "bin", "evener")
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("readlink %s: %v", link, err)
	}
	if target != installed {
		t.Fatalf("symlink target = %q, want %q", target, installed)
	}
}

func testReleaseArchive(t *testing.T, root string) []byte {
	t.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, bin := range []string{"evener", "evener-dev"} {
		body := fmt.Sprintf("#!/bin/sh\necho archive %s\n", bin)
		header := &tar.Header{
			Name: filepath.ToSlash(filepath.Join(root, bin)),
			Mode: 0o755,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestRunUpgrade_TooManyArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runUpgrade([]string{"snapshot", "extra"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("runUpgrade(too many args) error = nil, want error")
	}
	if !errors.Is(err, errTooManyUpgradeTargets) {
		t.Fatalf("error = %v, want errTooManyUpgradeTargets", err)
	}
}

func TestRunUpgrade_InvalidFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runUpgrade([]string{"--invalid-flag"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("runUpgrade(invalid flag) error = nil, want error")
	}
	if !strings.Contains(err.Error(), "-invalid-flag") {
		t.Fatalf("error = %v, want the flag-parse error naming -invalid-flag", err)
	}
	// The usage lists upgrade's own flags; the flag package's error line names
	// only the flag it rejected.
	if !strings.Contains(stderr.String(), "--prefix") {
		t.Fatalf("stderr = %q, want the flag error and usage there", stderr.String())
	}
	if got := stdout.String(); got != "" {
		t.Fatalf("stdout = %q, want empty", got)
	}
}

// An upgrade whose release cannot be downloaded fails, reports no success and
// installs nothing.
func TestRunUpgradeReportsAFailedDownload(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	prefix := filepath.Join(t.TempDir(), ".local")
	var stdout, stderr bytes.Buffer

	err := runUpgrade([]string{
		"--repo-url", server.URL,
		"--prefix", prefix,
		"--goos", "linux",
		"--goarch", "amd64",
		"snapshot",
	}, &stdout, &stderr)

	if err == nil {
		t.Fatal("runUpgrade succeeded although the release could not be downloaded")
	}
	if stdout.Len() != 0 {
		t.Fatalf("a failed upgrade reported on stdout: %q", stdout.String())
	}
	if _, statErr := os.Stat(filepath.Join(prefix, "share")); !os.IsNotExist(statErr) {
		t.Fatalf("a failed upgrade installed files under the prefix: stat error = %v", statErr)
	}
}
