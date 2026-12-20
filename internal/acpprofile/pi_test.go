package acpprofile

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPiEnvironmentTargetsOperatorPiAndDisablesSubagents(t *testing.T) {
	root := t.TempDir()
	first, second := t.TempDir(), t.TempDir()
	sep := string(os.PathListSeparator)
	t.Setenv("PATH", first+sep+second)
	managed := filepath.Join(root, "harnesses", "pi", "bin")
	writeScript(t, filepath.Join(managed, "pi-acp"), "#!/bin/sh\nexec \"$PI_ACP_PI_BIN\" \"$PI_ACP_SUBAGENTS\"\n")
	operator := writeScript(t, filepath.Join(first, "pi"), "#!/bin/sh\nprintf 'operator:%s' \"$*\"\n")
	writeScript(t, filepath.Join(second, "pi"), "#!/bin/sh\nprintf 'shadow:%s' \"$*\"\n")
	installAdapter(t, first, "node")
	if err := Enable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	p, err := Lookup(root, "pi")
	if err != nil {
		t.Fatal(err)
	}

	parent := []string{
		"PATH=" + first + sep + second,
		"HOME=/home/user",
		"PI_ACP_PI_BIN=/some/other/pi",
		"PI_ACP_SUBAGENTS=1",
	}
	env := p.Environment(parent)
	for _, want := range []string{
		"PATH=" + first + sep + second,
		"HOME=/home/user",
		"PI_ACP_PI_BIN=" + operator,
		"PI_ACP_SUBAGENTS=0",
	} {
		if !slices.Contains(env, want) {
			t.Fatalf("pi environment = %v, missing %q", env, want)
		}
	}
	if slices.Contains(env, "PI_ACP_PI_BIN=/some/other/pi") || slices.Contains(env, "PI_ACP_SUBAGENTS=1") {
		t.Fatalf("pi environment kept stale connector settings: %v", env)
	}

	t.Setenv("PI_ACP_PI_BIN", "/some/other/pi")
	t.Setenv("PI_ACP_SUBAGENTS", "1")
	out, err := p.NewCommand(t.Context(), t.TempDir()).CombinedOutput()
	if err != nil || string(out) != "operator:0" {
		t.Fatalf("pi connector execution output = %q, err = %v", out, err)
	}

	codexManaged := filepath.Join(root, "harnesses", "codex", "bin")
	installAdapter(t, codexManaged, "codex-acp")
	installAdapter(t, first, "codex")
	if err := Enable(root, "codex"); err != nil {
		t.Fatal(err)
	}
	codex, err := Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	codexEnv := codex.Environment(parent)
	if slices.ContainsFunc(codexEnv, func(entry string) bool { return strings.HasPrefix(entry, "PI_ACP_") }) {
		t.Fatalf("codex environment leaked pi settings: %v", codexEnv)
	}

	installAdapter(t, first, "pi-acp")
	for _, registry := range []string{
		"[[harness]]\nid='pi'\nenv=['PI_ACP_PI_BIN','PI_ACP_SUBAGENTS']\n",
		"[[harness]]\nid='pi'\ncommand='/bin/sh'\nenv=['PI_ACP_PI_BIN','PI_ACP_SUBAGENTS']\n",
	} {
		writeRegistry(t, root, registry)
		manual, err := Lookup(root, "pi")
		if err != nil {
			t.Fatal(err)
		}
		if got := manual.Environment(parent); !slices.Equal(got, parent) {
			t.Fatalf("manual pi environment = %v, want unchanged %v", got, parent)
		}
	}
}

func TestPiLoginExecutesResolvedOperatorPiWithoutArguments(t *testing.T) {
	root := t.TempDir()
	operatorDir := filepath.Join(t.TempDir(), "operator's $(exit 17); $HOME")
	shadowDir := t.TempDir()
	sep := string(os.PathListSeparator)
	t.Setenv("PATH", operatorDir+sep+shadowDir)
	managed := filepath.Join(root, "harnesses", "pi", "bin")
	writeScript(t, filepath.Join(managed, "pi-acp"), "#!/bin/sh\nexit 21\n")
	writeScript(t, filepath.Join(operatorDir, "pi"), "#!/bin/sh\nexec pi-login-companion \"$*\"\n")
	writeScript(t, filepath.Join(operatorDir, "pi-login-companion"), "#!/bin/sh\nprintf 'operator:%s' \"$*\"\n")
	writeScript(t, filepath.Join(shadowDir, "pi"), "#!/bin/sh\nprintf 'shadow:%s' \"$*\"\n")
	writeScript(t, filepath.Join(shadowDir, "pi-login-companion"), "#!/bin/sh\nprintf 'shadow:%s' \"$*\"\n")
	installAdapter(t, operatorDir, "node")
	if err := Enable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	row := inventoryByID(t, root, "pi")
	if row.LoginCommand == "" {
		t.Fatal("installed pi has no login command")
	}
	cmd := exec.Command("/bin/sh", "-c", row.LoginCommand)
	cmd.Env = []string{"PATH=" + shadowDir, "HOME=" + t.TempDir()}
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "operator:" {
		t.Fatalf("pi login command %q: output %q, err %v", row.LoginCommand, out, err)
	}

	t.Setenv("PATH", t.TempDir())
	if row := inventoryByID(t, root, "pi"); row.LoginCommand != "" {
		t.Fatalf("login without operator pi = %q", row.LoginCommand)
	}

	t.Setenv("PATH", operatorDir+sep+shadowDir)
	writeRegistry(t, root, "[[harness]]\nid='pi'\ncommand='/bin/sh'\n")
	if row := inventoryByID(t, root, "pi"); row.LoginCommand != "" {
		t.Fatalf("manual override login = %q", row.LoginCommand)
	}
}
