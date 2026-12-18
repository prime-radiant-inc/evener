package hub

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
)

func TestKnownPrivateDamageInvalidatesAvailabilityAndCheck(t *testing.T) {
	h, bin, row := managedCodex(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(bin)))
	r, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "check"})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "healthy connection", func() bool {
		e := row()
		return e.Connection == "opened" && e.Operation != nil && e.Operation.ID == r.Operation.ID
	})
	path := filepath.Join(bin, "companion")
	if err := os.WriteFile(path, []byte("damaged"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.inspect(root, "codex", nil); err == nil {
		t.Fatal("damaged bytes passed inspection")
	}
	if e := row(); !e.Registered || !e.RepairRequired || !e.LaunchBlocked || !e.Installed || e.Connection != "" || e.Operation != nil {
		t.Errorf("known damaged installation: %+v", e)
	}
	if _, err := acpprofile.Lookup(root, "codex"); err == nil {
		t.Error("known byte damage admitted")
	}
	if err := os.WriteFile(path, []byte("dependency"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := acpprofile.Lookup(root, "codex"); err != nil {
		t.Fatalf("restored bytes unavailable: %v", err)
	}
	if e := row(); !e.Registered || e.RepairRequired || e.LaunchBlocked || !e.Installed || e.Connection != "" || e.Operation != nil {
		t.Errorf("restoration revived an obsolete connection check: %+v", e)
	}
}

func TestDamagedPrivateRegistrationAllowsDisableAndIndependentSelection(t *testing.T) {
	for _, source := range []string{"manual", "external", "disabled"} {
		t.Run(source, func(t *testing.T) {
			h, bin, row := managedCodex(t)
			root := filepath.Dir(filepath.Dir(filepath.Dir(bin)))
			if err := os.Remove(filepath.Join(bin, "companion")); err != nil {
				t.Fatal(err)
			}
			if _, err := h.inspect(root, "codex", nil); err == nil {
				t.Fatal("missing companion passed inspection")
			}
			if source == "disabled" {
				if _, err := h.action(t.Context(), appwire.HarnessActionParams{Action: "disable", ID: "codex"}); err != nil {
					t.Fatal(err)
				}
				testwait.Until(t, "disable damaged registration", func() bool { return !row().Registered })
				return
			}
			want := "/bin/sh"
			if source == "manual" {
				if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness]]\nid='codex'\ncommand='/bin/sh'\n"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				want = filepath.Join(os.Getenv("PATH"), "codex-acp")
				if err := os.Symlink("/bin/sh", want); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(bin, "codex-acp")); err != nil {
					t.Fatal(err)
				}
			}
			p, err := acpprofile.Lookup(root, "codex")
			if e := row(); err != nil || p.Command != want || !e.Installed || !e.Registered || e.LaunchBlocked {
				t.Fatalf("independent selection: %+v, %v, %v", e, p, err)
			}
		})
	}
}
