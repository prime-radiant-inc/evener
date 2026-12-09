package acpprofile

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func installAdapter(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("not run during discovery"), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestManagedSelectionResolvesPrivateAdapter(t *testing.T) {
	root := t.TempDir()
	serviceBin := t.TempDir()
	t.Setenv("PATH", serviceBin)
	dir := filepath.Join(root, "harnesses", "pi", "bin")
	path := installAdapter(t, dir, "pi-acp")
	installAdapter(t, serviceBin, "pi-acp")
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses-managed.toml"), []byte("enabled=['pi']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := Lookup(root, "pi")
	if err != nil || p.Command != path {
		t.Fatalf("lookup: %v, %v", p, err)
	}
	if env := p.Environment([]string{"PATH=" + serviceBin}); !slices.Contains(env, "PATH="+dir+":"+serviceBin) {
		t.Fatal(env)
	}
	if env := p.Environment(nil); !slices.Contains(env, "PATH="+dir+":/usr/bin:/bin") {
		t.Fatal(env)
	}
	writeRegistry(t, root, "[[harness]]\nid='pi'\ncommand='/absent/executable'\n")
	if _, err := Lookup(root, "pi"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestInventoryReportsManualAndBuiltInState(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	installAdapter(t, bin, "pi-acp")
	installAdapter(t, bin, "opencode")
	writeRegistry(t, root, "[[harness]]\nid='pi'\ncommand='/absent/executable'\n[[harness]]\nid='mine'\ncommand='/bin/sh'\n")
	rows, err := Inventory(root)
	if err != nil || len(rows) != 6 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		manual := row.ID == "pi" || row.ID == "mine"
		installed := row.ID == "mine" || row.ID == "opencode"
		if seen[row.ID] || row.Registered != manual || row.Manual != manual || row.Installed != installed || row.BuiltIn != (row.ID != "mine") || row.Label == "" {
			t.Fatal(row)
		}
		seen[row.ID] = true
		if manual && row.ConfigPath != filepath.Join(root, "acp-harnesses.toml") || !manual && row.ConfigPath != "" {
			t.Fatal(row)
		}
	}
	for _, id := range []string{"pi", "mine", "opencode", "codex", "claude", "antigravity"} {
		if !seen[id] {
			t.Fatal(id)
		}
	}
}

func TestRegistryEditsAffectOnlyManagedSelections(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	if err := Enable(root, "pi"); err == nil {
		t.Fatal("enabled missing adapter")
	}
	installAdapter(t, bin, "pi-acp")
	if err := Enable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	if _, err := Lookup(root, "pi"); err != nil {
		t.Fatal(err)
	}
	body := "# preserve formatting\n[[harness]]\nid='pi'\ncommand='/absent/executable'\n"
	writeRegistry(t, root, body)
	for _, edit := range []func(string, string) error{Enable, Disable} {
		if err := edit(root, "pi"); err == nil {
			t.Fatal("edited manual row")
		}
		if err := edit(root, "bogus"); err == nil {
			t.Fatal("edited unknown row")
		}
	}
	manual := filepath.Join(root, "acp-harnesses.toml")
	got, err := os.ReadFile(manual)
	if err != nil || string(got) != body {
		t.Fatalf("manual=%q err=%v", got, err)
	}
	writeRegistry(t, root, "[[invalid")
	if err := Disable(root, "pi"); err == nil {
		t.Fatal("ignored malformed manual data")
	}
	if _, err := Inventory(root); err == nil {
		t.Fatal("inventoried malformed registry")
	}
	if err := os.Remove(manual); err != nil {
		t.Fatal(err)
	}
	if _, err := Lookup(root, "pi"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(bin, "pi-acp")); err != nil {
		t.Fatal(err)
	}
	rows, err := Inventory(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == "pi" && (!row.Registered || row.Installed) {
			t.Fatal(row)
		}
	}
	if err := Disable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	installAdapter(t, bin, "pi-acp")
	if _, err := Lookup(root, "pi"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(manual); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestConcurrentEnableRetainsEverySelection(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	start := make(chan struct{})
	errs := make(chan error, len(recipes))
	for id, recipe := range recipes {
		installAdapter(t, bin, recipe.Command)
		go func() { <-start; errs <- Enable(root, id) }()
	}
	close(start)
	for range recipes {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	listed, err := Load(root)
	if err != nil || len(listed) != len(recipes) {
		t.Fatalf("listed=%v err=%v", listed, err)
	}
}

func TestManagedCodexEnvironmentPinsItsRuntime(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	dir := filepath.Join(root, "harnesses", "codex", "bin")
	installAdapter(t, dir, "codex-acp")
	if err := Enable(root, "codex"); err != nil {
		t.Fatal(err)
	}
	parent := []string{"PATH=" + bin, "CODEX_PATH=/some/other/codex"}
	p, err := Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if env := p.Environment(parent); !slices.Contains(env, "CODEX_PATH="+filepath.Join(dir, "codex")) || slices.Contains(env, parent[1]) {
		t.Fatal(env)
	}
	installAdapter(t, bin, "codex-acp")
	writeRegistry(t, root, "[[harness]]\nid='codex'\nenv=['CODEX_PATH']\n")
	p, err = Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if env := p.Environment(parent); !slices.Equal(env, parent) {
		t.Fatal(env)
	}
}
