package acpinstall

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
			h := platform{"linux", arch, t.TempDir()}
			loader := filepath.Join(h.root, path)
			if err := os.MkdirAll(filepath.Dir(loader), 0755); err != nil {
				t.Fatal(err)
			}
			for _, minor := range []int{0, 9, 17, 26, 28} {
				version := fmt.Sprintf("2.%d", minor)
				if minor != 0 {
					probe := "#!/bin/sh\n[ \"$1\" = libc.so.6 ] || exit 1\nprintf 'GNU C Library (fixture) stable release version " + version + ".\\n'\n"
					if err := os.WriteFile(loader, []byte(probe), 0755); err != nil {
						t.Fatal(err)
					}
				}
				for id, min := range map[string]int{"antigravity": 0, "opencode": 17, "claude": 26, "pi": 28, "codex": 28} {
					supported := minor >= min
					r, known := h.describe(id)
					if !known || r.Supported != supported {
						t.Errorf("%s/%q: supported = %v, want %v", id, version, r.Supported, supported)
					}
					if !supported {
						observed := version
						if minor == 0 {
							observed = path
						}
						if !strings.Contains(r.UnsupportedReason, observed) || !strings.Contains(r.UnsupportedReason, fmt.Sprintf("2.%d", min)) {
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
