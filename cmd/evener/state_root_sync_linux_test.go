package main

import (
	"context"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/auth/githubcopilot"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic/fsatomictest"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
)

// Any of these can be the first to write under a new state or config root. It
// syncs the root's name, or a power cut would take all that is stored there
// later.
func TestTheFirstWriterUnderANewRootSyncsItsName(t *testing.T) {
	t.Parallel()
	for name, use := range map[string]func(root string) error{
		"openai login": func(root string) error {
			return authopenai.SaveAuth(root, "openai", authopenai.AuthRecord{})
		},
		"github copilot login": func(root string) error {
			return githubcopilot.WithRecordLock(root, "github-copilot", func() error { return nil })
		},
		"mcp login": func(root string) error {
			_, err := mcpauth.OpenStore(mcpauth.StoreRootForStateDir(root))
			return err
		},
		"models refresh": func(root string) error {
			snapshot, _, err := registry.EmbeddedSnapshot()
			if err != nil {
				return err
			}
			_, err = registry.Refresh(context.Background(), registry.RefreshOptions{StateRoot: root, Force: true, Fetcher: func(context.Context, string) ([]byte, string, bool, error) {
				return snapshot, "", false, nil
			}})
			return err
		},
		"providers add": func(root string) error {
			return registry.WriteConfigFile(filepath.Join(root, "providers.toml"), &registry.Layer{})
		},
		"harness options": func(root string) error {
			return acpprofile.SaveAdvertisedOptions(root, "codex", "1", nil)
		},
		"daemon socket": func(root string) error {
			return rendezvous.EnsureDir(filepath.Join(root, userdirs.RendezvousDirName))
		},
		"daemon entry": func(root string) error {
			_, err := rendezvous.Write(filepath.Join(root, userdirs.RendezvousDirName), rendezvous.Entry{PID: 1})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			opens := fsatomictest.DirOpens(t, home)
			for _, wantSync := range []bool{true, false} {
				if err := use(filepath.Join(home, "evener")); err != nil {
					t.Fatal(err)
				}
				if n := opens(); (n != 0) != wantSync {
					t.Fatalf("syncs of the home directory = %d, want any: %t", n, wantSync)
				}
			}
		})
	}
}
