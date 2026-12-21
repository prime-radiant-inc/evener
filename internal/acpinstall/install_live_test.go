package acpinstall

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/internal/acpclient"
)

// TestLiveInstall downloads official releases into an empty host
// state root and requests an ACP session. It never sends a prompt.
func TestLiveInstall(t *testing.T) {
	if os.Getenv("EVENER_ACP_INSTALL_E2E") != "1" {
		t.Skip("requires real release downloads")
	}
	for _, id := range []string{"codex", "claude", "pi"} {
		t.Run(id, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			defer cancel()
			if r, _ := Describe(id); !r.Supported {
				t.Skip("no distribution for this platform")
			}
			root := t.TempDir()
			if err := Install(ctx, root, id); err != nil {
				t.Fatal(err)
			}
			if ok, err := Inspect(root, id); !ok || err != nil {
				t.Fatalf("verified=%t: %v", ok, err)
			}
			bin := filepath.Join(root, "harnesses", id, "bin")
			env := []string{"HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(), "PATH=" + bin + ":" + os.Getenv("PATH")}
			if id == "pi" {
				pi, err := exec.LookPath("pi")
				if err != nil {
					t.Skip("operator Pi executable is not on PATH")
				}
				pi, err = filepath.Abs(pi)
				if err != nil {
					t.Fatal(err)
				}
				env = append(env, "PI_ACP_PI_BIN="+pi)
			}
			entry := filepath.Join(bin, components(id)[0].name)
			if st, err := os.Lstat(entry); err != nil || !st.Mode().IsRegular() {
				t.Fatalf("bad entry point %s: %v", entry, err)
			}
			cmd := exec.Command(entry)
			cmd.Env, cmd.Dir = env, t.TempDir()
			s, err := acpclient.Open(ctx, cmd, cmd.Dir, "", nil, nil, nil)
			needsLogin := id == "codex"
			if needsLogin && errors.Is(err, acpclient.ErrStartAuthRequired) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			})
			if needsLogin || s.ID() == "" {
				t.Fatal("unexpected unauthenticated session outcome")
			}
		})
	}
}
