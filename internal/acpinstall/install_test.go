package acpinstall

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallPublishesOnlyCompleteVerifiedRecipe(t *testing.T) {
	data := []byte("#!/bin/sh\nexit 0\n")
	for _, format := range []string{"tgz", "zip"} {
		t.Run(format, func(t *testing.T) {
			var b bytes.Buffer
			switch format {
			case "tgz":
				z := gzip.NewWriter(&b)
				w := tar.NewWriter(z)
				if err := w.WriteHeader(&tar.Header{Name: "release/adapter", Size: int64(len(data)), Mode: 0755}); err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write(data)
				_ = w.Close()
				_ = z.Close()
			case "zip":
				z := zip.NewWriter(&b)
				w, err := z.Create("release/adapter")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write(data)
				_ = z.Close()
			}
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests++; _, _ = w.Write(b.Bytes()) }))
			defer srv.Close()
			root := t.TempDir()
			a := artifact{name: "adapter", version: "1", url: srv.URL, sha256: fmt.Sprintf("%x", sha256.Sum256(b.Bytes())), format: format, member: "release/adapter"}
			second := a
			second.name = "runtime"
			second.sha256 = "invalid"
			dst := filepath.Join(root, "demo")
			if err := install(t.Context(), dst, []artifact{a, second}); err == nil {
				t.Fatal("accepted corrupted companion")
			}
			if _, err := os.Lstat(dst); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			second.sha256 = a.sha256
			arts := []artifact{a, second}
			if err := install(t.Context(), dst, arts); err != nil {
				t.Fatal(err)
			}
			if ok, err := inspect(dst, arts); !ok || err != nil {
				t.Fatalf("verified=%v: %v", ok, err)
			}
			p := filepath.Join(dst, "bin", "runtime")
			got, err := os.ReadFile(p)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("content=%q: %v", got, err)
			}
			count := requests
			bin := filepath.Dir(p)
			other := filepath.Join(root, "other")
			if err := os.Rename(bin, other); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, bin); err != nil {
				t.Fatal(err)
			}
			if ok, err := inspect(dst, arts); ok || err == nil {
				t.Fatal("accepted redirected installation")
			}
			if err := os.Remove(bin); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(other, bin); err != nil {
				t.Fatal(err)
			}
			if err := install(t.Context(), dst, arts); err != nil || requests != count {
				t.Fatalf("replayed successful install: %v", err)
			}
			if err := os.WriteFile(p, []byte("manually modified"), 0755); err != nil {
				t.Fatal(err)
			}
			if ok, err := inspect(dst, arts); ok || RepairComponent(err) != second.name {
				t.Fatal("accepted changed runtime")
			}
			if err := install(t.Context(), dst, arts); err == nil || requests != count {
				t.Fatal("reinstalled over changed runtime")
			}
		})
	}
}

func TestRuntimeVerificationRequiresExecutableLoader(t *testing.T) {
	bin := t.TempDir()
	p := filepath.Join(bin, "node")
	if err := os.WriteFile(p, []byte("#!/nonexistent-interpreter\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := probeRuntimes(t.Context(), bin, t.TempDir(), []artifact{{name: "node"}}); RepairComponent(err) != "node" {
		t.Fatalf("did not identify unusable runtime: %v", err)
	}
}

func TestInstallLeavesUnmanagedDirectoryAlone(t *testing.T) {
	root := t.TempDir()
	dst := filepath.Join(root, "demo")
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := install(t.Context(), dst, []artifact{{name: "adapter", url: "invalid"}}); err == nil {
		t.Fatal("replaced unmanaged directory")
	}
	names, err := os.ReadDir(dst)
	if err != nil || len(names) != 0 {
		t.Fatal(names, err)
	}
}
