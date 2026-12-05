package hub

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars/userdirs"
)

// managerModelListStateRoot isolates the controller's ACP profile registry so
// a developer's installed harness cannot decide what these tests observe.
func managerModelListStateRoot(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeManagerModelListProfile(t *testing.T, root, id string) {
	t.Helper()
	body := "[[harness]]\nid='" + id + "'\ncommand='/bin/sh'\n"
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// A Manager's model_list carries the selected host in Harness. A local ACP
// profile sharing that name must not shadow the connected host's catalog,
// while a profile with no connected host of that name still answers empty.
func TestManagerModelListPreservesSelectedHost(t *testing.T) {
	for _, tc := range []struct {
		name       string
		host       string
		profile    string
		wantModels bool
	}{
		{name: "connected host only", host: "remote", wantModels: true},
		{name: "connected host with same-named profile", host: "remote", profile: "remote", wantModels: true},
		{name: "profile only", host: "fixture", profile: "fixture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := managerModelListStateRoot(t)
			if tc.profile != "" {
				writeManagerModelListProfile(t, root, tc.profile)
			}
			owner, _, remote, caller := managerReadFixture(t)
			remote.models = appwire.ModelListResponse{Data: []appwire.ModelDescriptor{{Provider: "remote-provider", Model: "remote-model"}}}
			models := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{
				Models: &appwire.ModelListParams{Harness: tc.host},
			}).Models
			if models == nil {
				t.Fatal("Manager received no model catalog")
			}
			if tc.wantModels {
				if len(models.Data) != 1 || models.Data[0].Provider != "remote-provider" || models.Data[0].Model != "remote-model" {
					t.Fatalf("selected host catalog = %+v, want remote-provider/remote-model", models.Data)
				}
				if len(remote.modelCalls) != 1 || remote.modelCalls[0].Harness != "" {
					t.Fatalf("connected host calls = %+v, want one resolved-host call", remote.modelCalls)
				}
				return
			}
			if len(models.Data) != 0 {
				t.Fatalf("profile-only catalog = %+v, want empty", models.Data)
			}
			if len(remote.modelCalls) != 0 {
				t.Fatalf("profile-only query reached the connected host: %+v", remote.modelCalls)
			}
		})
	}
}
