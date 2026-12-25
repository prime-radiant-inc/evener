package acpprofile

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func writeRegistry(t *testing.T, root, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}
func TestRegistryRequiresInstalledOptIn(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	for _, recipe := range []struct {
		id, exe string
		args    []string
	}{{"opencode", "opencode", []string{"acp"}}, {"pi", "pi-acp", nil}, {"antigravity", "agy", []string{"acp"}}, {"claude", "claude-agent-acp", nil}, {"codex", "codex-acp", nil}} {
		exe := filepath.Join(bin, recipe.exe)
		if err := os.WriteFile(exe, []byte("must not be run during discovery"), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := Lookup(root, recipe.id); err == nil {
			t.Fatal("unconfigured recipe returned")
		}
		writeRegistry(t, root, fmt.Sprintf("[[harness]]\nid=%q\n", recipe.id))
		p, err := Lookup(root, recipe.id)
		if err != nil || p.Command != exe || !slices.Equal(p.Args, recipe.args) {
			t.Fatalf("profile=%+v err=%v", p, err)
		}
	}
	t.Chdir(bin)
	t.Setenv("PATH", ".")
	if ps, err := Load(root); err != nil || len(ps) != 0 {
		t.Fatalf("checkout provided executable: %+v %v", ps, err)
	}
}
func TestRegistryCustomAuthority(t *testing.T) {
	root := t.TempDir()
	writeRegistry(t, root, "[[harness]]\nid='fixture'\nlabel='Fixture'\ncommand='/bin/sh'\nargs=['one arg']\nenv=['VENDOR_TOKEN','EVENER_HUB_TOKEN','EVENER_CREDENTIALS_CONFIG','EVENER_ACP_DIAGNOSTIC_FILE']\n")
	p, err := Lookup(root, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if p.Label != "Fixture" || p.Command != "/bin/sh" || !slices.Equal(p.Args, []string{"one arg"}) {
		t.Fatal(p)
	}
	got := p.Environment([]string{"HOME=/host", "USER=jesse", "LOGNAME=jesse", "PATH=.:/host/bin:relative", "EVENER_HUB_TOKEN=bearer", "EVENER_CREDENTIALS_CONFIG=secret", "EVENER_ACP_DIAGNOSTIC_FILE=/run/launch.diagnostic.json", "VENDOR_TOKEN=selected", "OTHER_API_KEY=private"})
	if !slices.Equal(got, []string{"HOME=/host", "USER=jesse", "LOGNAME=jesse", "PATH=/host/bin", "VENDOR_TOKEN=selected"}) {
		t.Fatalf("unexpected filtered environment: %v", got)
	}
	if emptyUser := p.Environment([]string{"HOME=/host", "USER=", "LOGNAME=   ", "PATH=/host/bin"}); !slices.Equal(emptyUser, []string{"HOME=/host", "PATH=/host/bin"}) {
		t.Fatalf("empty USER/LOGNAME should be omitted: %v", emptyUser)
	}
	for _, body := range []string{"id='fixture'\ncommand='./agent'", "id='local'\ncommand='/bin/sh'", "id='evener'\ncommand='/bin/sh'", "id='--flag'\ncommand='/bin/sh'", "id='unknown'", "id='dup'\ncommand='/bin/sh'\n[[harness]]\nid='dup'\ncommand='/bin/sh'"} {
		writeRegistry(t, root, "[[harness]]\n"+body+"\n")
		if _, err := Load(root); err == nil {
			t.Fatalf("accepted invalid profile %s", body)
		}
	}
}
