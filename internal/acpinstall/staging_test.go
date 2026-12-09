//go:build unix

package acpinstall

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestRecoverKilledInstaller(t *testing.T) {
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	w, err := z.Create("adapter")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("download witness")); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))
	if url := os.Getenv("EVENER_TEST_KILL_INSTALL_URL"); url != "" {
		err := install(t.Context(), filepath.Join(os.Getenv("EVENER_TEST_KILL_INSTALL_ROOT"), "harnesses", "codex"), []artifact{{name: "adapter", url: url + "/first", member: "adapter", format: "zip", sha256: sum}, {name: "second", url: url + "/second", sha256: "pending"}})
		t.Fatalf("installer returned before kill: %v", err)
	}
	root := t.TempDir()
	parent := filepath.Join(root, "harnesses")
	unknown := filepath.Join(parent, ".install-123", "my-download")
	if err := os.MkdirAll(filepath.Dir(unknown), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unknown, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/first" {
			_, _ = w.Write(archive.Bytes())
			return
		}
		close(ready)
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRecoverKilledInstaller$")
	cmd.Env = append(os.Environ(), "EVENER_TEST_KILL_INSTALL_ROOT="+root, "EVENER_TEST_KILL_INSTALL_URL="+srv.URL)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var download string
	if err := filepath.WalkDir(parent, func(path string, e os.DirEntry, err error) error {
		if err == nil && e.Name() == sum {
			download = path
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	checkLive := func() {
		t.Helper()
		got, err := os.ReadFile(download)
		if err != nil || !bytes.Equal(got, archive.Bytes()) {
			t.Fatalf("missing verified download: %s, %v", download, err)
		}
	}
	checkLive()
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := Install(stopped, root, "codex"); err == nil {
		t.Fatal("canceled install succeeded")
	}
	checkLive()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != -1 {
		t.Fatalf("installer was not killed: %v %s", err, &out)
	}
	checkLive()
	if err := RecoverStaging(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(download); !os.IsNotExist(err) {
		t.Fatalf("abandoned download still present: %s (%v)", download, err)
	}
	if got, err := os.ReadFile(unknown); err != nil || string(got) != "keep" {
		t.Fatal("lost unrelated work", err)
	}
}

func TestRecoverStagingLeavesCopiedLeaseAlone(t *testing.T) {
	work, release, err := newStaging(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	original := filepath.Dir(work)
	marker, err := os.ReadFile(filepath.Join(original, stageMarker))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	copyDir := filepath.Join(root, "harnesses", filepath.Base(original))
	if err := os.MkdirAll(filepath.Join(copyDir, "work"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyDir, stageMarker), marker, 0600); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(copyDir, "work", "notes")
	if err := os.WriteFile(userFile, []byte("user data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RecoverStaging(root); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(userFile); err != nil || string(got) != "user data" {
		t.Fatalf("user data changed: %q, %v", got, err)
	}
}
