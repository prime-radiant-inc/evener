package acpinstall

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type blockedDownload int

func (n *blockedDownload) RoundTrip(*http.Request) (*http.Response, error) {
	*n++
	return nil, errors.New("offline fixture")
}

func TestLinuxRuntimeAdmission(t *testing.T) {
	var requests blockedDownload
	original := http.DefaultTransport
	http.DefaultTransport = &requests
	t.Cleanup(func() { http.DefaultTransport = original })
	for arch, path := range map[string]string{"amd64": "lib64/ld-linux-x86-64.so.2", "arm64": "lib/ld-linux-aarch64.so.1"} {
		t.Run(arch, func(t *testing.T) {
			root := t.TempDir()
			loader := filepath.Join(root, path)
			if err := os.MkdirAll(filepath.Dir(loader), 0755); err != nil {
				t.Fatal(err)
			}
			for _, minor := range []int{0, 9, 17, 26, 28} {
				h := platform{os: "linux", arch: arch, root: root}
				version := fmt.Sprintf("2.%d", minor)
				if minor != 0 {
					probe := "#!/bin/sh\n[ \"$1\" = libc.so.6 ] || exit 1\nprintf 'GNU C Library (fixture) stable release version " + version + ".\\n'\n"
					if err := os.WriteFile(loader, []byte(probe), 0755); err != nil {
						t.Fatal(err)
					}
				}
				for id, minimum := range map[string]int{"antigravity": 0, "opencode": 17, "claude": 26, "pi": 28, "codex": 28} {
					supported := minor >= minimum
					r, known := h.describe(id)
					if !known || r.Supported != supported {
						t.Errorf("%s/%q: supported = %v, want %v", id, version, r.Supported, supported)
					}
					if !supported {
						observed := version
						if minor == 0 {
							observed = path
						}
						if !strings.Contains(r.UnsupportedReason, observed) || !strings.Contains(r.UnsupportedReason, fmt.Sprintf("2.%d", minimum)) {
							t.Errorf("%s: diagnostic omitted observed or required runtime: %s", id, r.UnsupportedReason)
						}
					}
					requests = 0
					err := h.install(t.Context(), t.TempDir(), id)
					if err == nil || (requests != 0) != supported {
						t.Errorf("%s/%q: download attempts=%d, err=%v, want download=%v", id, version, requests, err, supported)
					}
				}
			}
		})
	}
}

func TestInventorySharesLoaderObservation(t *testing.T) {
	h := platform{os: "linux", arch: "amd64", root: t.TempDir()}
	loader := filepath.Join(h.root, "lib64", "ld-linux-x86-64.so.2")
	if err := os.MkdirAll(filepath.Dir(loader), 0755); err != nil {
		t.Fatal(err)
	}
	const probe = "#!/bin/sh\necho run >> launches\nread -r version < version\necho \"release version $version.\"\n"
	if err := os.WriteFile(loader, []byte(probe), 0755); err != nil {
		t.Fatal(err)
	}
	setVersion := func(v string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(h.root, "version"), []byte(v+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	setVersion("2.26")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.install(canceled, t.TempDir(), "claude"); err == nil {
		t.Fatal("canceled install succeeded")
	}
	var wg sync.WaitGroup
	for range 3 {
		for _, id := range []string{"pi", "codex", "claude", "opencode", "antigravity"} {
			wg.Go(func() {
				r, _ := h.describe(id)
				if want := id != "pi" && id != "codex"; r.Supported != want {
					t.Errorf("%s supported=%t, want %t", id, r.Supported, want)
				}
			})
		}
	}
	wg.Wait()
	runs, err := os.ReadFile(filepath.Join(h.root, "launches"))
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(runs), "\n"); count != 1 {
		t.Fatalf("inventory launched loader %d times, want 1", count)
	}
	setVersion("2.17")
	var requests blockedDownload
	original := http.DefaultTransport
	http.DefaultTransport = &requests
	t.Cleanup(func() { http.DefaultTransport = original })
	if err := h.install(t.Context(), t.TempDir(), "claude"); err == nil || requests != 0 {
		t.Fatalf("install reused a stale inventory offer: err=%v, downloads=%d", err, requests)
	}
	setVersion("2.28")
	if r, _ := h.describe("pi"); r.Supported {
		t.Fatal("warm inventory unexpectedly probed again")
	}
	if ttl := time.Until(h.loaderCache.expires); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("inventory observation expiry: %v", ttl)
	}
	h.loaderCache.expires = time.Now().Add(-time.Second)
	if r, _ := h.describe("pi"); !r.Supported {
		t.Fatal("expired inventory did not discover upgraded libc")
	}
}
