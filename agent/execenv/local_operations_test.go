package execenv

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

// --- Glob (was 0%) -------------------------------------------------------

func TestGlob_DefaultBase_NewestFirstTiesByPath(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)

	// Three .go files: two share a mtime (tie -> lexical), one is newer.
	for _, name := range []string{"aaa.go", "bbb.go", "zzz.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("package x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	older := time.Now().Add(-2 * time.Hour)
	newer := time.Now().Add(-1 * time.Hour)
	for _, name := range []string{"aaa.go", "bbb.go"} {
		if err := os.Chtimes(filepath.Join(dir, name), older, older); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(filepath.Join(dir, "zzz.go"), newer, newer); err != nil {
		t.Fatal(err)
	}

	got, err := env.Glob(t.Context(), "*.go", "")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	want := []string{
		filepath.Join(dir, "zzz.go"), // newest
		filepath.Join(dir, "aaa.go"), // tie, lexical first
		filepath.Join(dir, "bbb.go"),
	}
	if len(got) != len(want) {
		t.Fatalf("Glob returned %d results, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Glob order[%d] = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}

func TestGlob_RelativeAndAbsoluteBase(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "c.txt"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(dir)

	rel, err := env.Glob(t.Context(), "*.txt", "sub")
	if err != nil {
		t.Fatalf("Glob relative base: %v", err)
	}
	if len(rel) != 1 || rel[0] != filepath.Join(sub, "c.txt") {
		t.Fatalf("Glob relative base = %v, want [%s]", rel, filepath.Join(sub, "c.txt"))
	}

	abs, err := env.Glob(t.Context(), "*.txt", sub)
	if err != nil {
		t.Fatalf("Glob absolute base: %v", err)
	}
	if len(abs) != 1 || abs[0] != filepath.Join(sub, "c.txt") {
		t.Fatalf("Glob absolute base = %v, want [%s]", abs, filepath.Join(sub, "c.txt"))
	}
}

func TestGlob_DoublestarPattern(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "sub", "d")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "c.txt"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "e.txt"), []byte("e"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(dir)

	got, err := env.Glob(t.Context(), "**/*.txt", "")
	if err != nil {
		t.Fatalf("Glob doublestar: %v", err)
	}
	set := map[string]bool{}
	for _, m := range got {
		set[m] = true
	}
	for _, want := range []string{
		filepath.Join(dir, "sub", "c.txt"),
		filepath.Join(nested, "e.txt"),
	} {
		if !set[want] {
			t.Fatalf("doublestar glob missing %q; got %v", want, got)
		}
	}
}

func TestGlob_BraceAlternatives(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"one.ts", "two.tsx", "three.css", "four.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got, err := NewLocalExecutionEnvironment(dir).Glob(t.Context(), "*.{ts,tsx,css}", "")
	if err != nil {
		t.Fatalf("Glob brace alternatives: %v", err)
	}
	if len(got) != 3 || strings.HasSuffix(got[0], "four.go") {
		t.Fatalf("Glob brace alternatives = %v, want exactly the three requested extensions", got)
	}
}

func TestGlob_InvalidPattern(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.Glob(t.Context(), "[", ""); err == nil {
		t.Fatal("expected error for malformed glob pattern")
	}
}

// --- filteredEnv / filteredEnvWithPolicy ---------------------------------

func TestFilteredEnv_DenyAndAllowExtras(t *testing.T) {
	t.Setenv("FOO_SECRET", "s")
	t.Setenv("NORMAL_VAR", "ok")
	env := filteredEnv(map[string]string{
		"EXTRA_TOKEN": "leak", // denied extra
		"EXTRA_OK":    "keep", // allowed extra
	})
	m := envToMap(env)
	if _, ok := m["FOO_SECRET"]; ok {
		t.Fatal("FOO_SECRET should be denied")
	}
	if _, ok := m["EXTRA_TOKEN"]; ok {
		t.Fatal("EXTRA_TOKEN should be denied")
	}
	if m["NORMAL_VAR"] != "ok" {
		t.Fatal("NORMAL_VAR should pass through")
	}
	if m["EXTRA_OK"] != "keep" {
		t.Fatal("EXTRA_OK extra should pass through")
	}
}

func TestFilteredEnvWithPolicy_All(t *testing.T) {
	t.Setenv("SOME_SECRET", "sekret")
	env := filteredEnvWithPolicy(EnvPolicyAll, map[string]string{"X": "1"})
	m := envToMap(env)
	if m["SOME_SECRET"] != "sekret" {
		t.Fatal("EnvPolicyAll should include sensitive parent vars")
	}
	if m["X"] != "1" {
		t.Fatal("EnvPolicyAll should include extra vars")
	}
}

func TestFilteredEnvWithPolicy_None(t *testing.T) {
	t.Setenv("SOME_MARKER", "present")
	env := filteredEnvWithPolicy(EnvPolicyNone, map[string]string{"X": "1"})
	m := envToMap(env)
	if _, ok := m["SOME_MARKER"]; ok {
		t.Fatal("EnvPolicyNone should not inherit parent vars")
	}
	if m["X"] != "1" {
		t.Fatal("EnvPolicyNone should include only extras")
	}
	if len(m) != 1 {
		t.Fatalf("EnvPolicyNone should carry only the one extra; got %d vars", len(m))
	}
}

func TestFilteredEnvWithPolicy_CoreOnly(t *testing.T) {
	t.Setenv("SOME_MARKER", "present")
	t.Setenv("PATH", "/usr/bin")
	env := filteredEnvWithPolicy(EnvPolicyCoreOnly, map[string]string{"X": "1"})
	m := envToMap(env)
	if _, ok := m["PATH"]; !ok {
		t.Fatal("CoreOnly should include PATH")
	}
	if _, ok := m["SOME_MARKER"]; ok {
		t.Fatal("CoreOnly should exclude arbitrary parent vars")
	}
	if m["X"] != "1" {
		t.Fatal("CoreOnly should include extras")
	}
}

// A spawned go must see the Go settings the sandbox resolved at session start:
// the go env file (GOENV, else under the user config directory XDG_CONFIG_HOME
// moves) and the build cache the overlay serves (GOCACHE, else under
// XDG_CACHE_HOME). Core-only environments keep all four.
func TestFilteredEnvWithPolicy_CoreOnlyKeepsGoEnvFileLocation(t *testing.T) {
	t.Setenv("GOENV", "/custom/go/env")
	t.Setenv("XDG_CONFIG_HOME", "/custom/config")
	t.Setenv("XDG_CACHE_HOME", "/custom/cache")
	t.Setenv("GOCACHE", "/custom/gocache")
	m := envToMap(filteredEnvWithPolicy(EnvPolicyCoreOnly, nil))
	for name, want := range map[string]string{"GOENV": "/custom/go/env", "XDG_CONFIG_HOME": "/custom/config", "XDG_CACHE_HOME": "/custom/cache", "GOCACHE": "/custom/gocache"} {
		if m[name] != want {
			t.Errorf("CoreOnly must keep %s=%q, got %q", name, want, m[name])
		}
	}
}

func TestFilteredEnvWithPolicy_Default_FiltersSensitive(t *testing.T) {
	t.Setenv("DEF_SECRET", "s")
	t.Setenv("DEF_NORMAL", "ok")
	env := filteredEnvWithPolicy(EnvPolicyDefault, nil)
	m := envToMap(env)
	if _, ok := m["DEF_SECRET"]; ok {
		t.Fatal("Default policy should filter sensitive vars")
	}
	if m["DEF_NORMAL"] != "ok" {
		t.Fatal("Default policy should keep normal vars")
	}
}

func envToMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

func TestFilteredEnvWithPolicy(t *testing.T) {
	tests := []struct {
		name    string
		policy  EnvVarPolicy
		parent  map[string]string
		extras  map[string]string
		present []string
		absent  []string
		want    map[string]string
		wantLen int
	}{
		{
			name:    "default filters sensitive parent variables",
			policy:  EnvPolicyDefault,
			parent:  map[string]string{"MY_API_KEY": "secret", "MY_SECRET": "secret2"},
			present: []string{"PATH"},
			absent:  []string{"MY_API_KEY", "MY_SECRET"},
		},
		{
			name:   "default filters secret extras and keeps ordinary ones",
			policy: EnvPolicyDefault,
			parent: map[string]string{"FOO_SECRET": "s", "NORMAL_VAR": "ok"},
			extras: map[string]string{"EXTRA_TOKEN": "leak", "EXTRA_OK": "keep"},
			absent: []string{"FOO_SECRET", "EXTRA_TOKEN"},
			want:   map[string]string{"NORMAL_VAR": "ok", "EXTRA_OK": "keep"},
		},
		{
			name:    "default keeps language toolchain variables",
			policy:  EnvPolicyDefault,
			parent:  map[string]string{"CARGO_HOME": "/test/CARGO_HOME", "NVM_DIR": "/test/NVM_DIR", "RUSTUP_HOME": "/test/RUSTUP_HOME", "PYENV_ROOT": "/test/PYENV_ROOT"},
			present: []string{"CARGO_HOME", "NVM_DIR", "RUSTUP_HOME", "PYENV_ROOT"},
		},
		{
			name:    "default excludes token password and credential names",
			policy:  EnvPolicyDefault,
			parent:  map[string]string{"MY_TOKEN": "secret", "DB_PASSWORD": "secret", "AWS_CREDENTIAL": "secret", "SAFE_VAR": "visible"},
			absent:  []string{"MY_TOKEN", "DB_PASSWORD", "AWS_CREDENTIAL"},
			present: []string{"SAFE_VAR"},
		},
		{
			name:   "all includes sensitive parent variables and extras",
			policy: EnvPolicyAll,
			parent: map[string]string{"SOME_SECRET": "sekret"},
			extras: map[string]string{"X": "1"},
			want:   map[string]string{"SOME_SECRET": "sekret", "X": "1"},
		},
		{
			name:    "none inherits no parent variables and carries only extras",
			policy:  EnvPolicyNone,
			parent:  map[string]string{"SOME_MARKER": "present"},
			extras:  map[string]string{"X": "1"},
			absent:  []string{"SOME_MARKER"},
			want:    map[string]string{"X": "1"},
			wantLen: 1,
		},
		{
			name:    "core only keeps PATH and excludes arbitrary parent variables",
			policy:  EnvPolicyCoreOnly,
			parent:  map[string]string{"SOME_MARKER": "present", "PATH": "/usr/bin"},
			extras:  map[string]string{"X": "1"},
			present: []string{"PATH"},
			absent:  []string{"SOME_MARKER"},
			want:    map[string]string{"X": "1"},
		},
		{
			// A spawned go must see the Go settings the sandbox resolved at session start:
			// the go env file (GOENV, else under the user config directory XDG_CONFIG_HOME
			// moves) and the build cache the overlay serves (GOCACHE, else under
			// XDG_CACHE_HOME). Core-only environments keep all four.
			name:   "core only keeps Go environment settings",
			policy: EnvPolicyCoreOnly,
			parent: map[string]string{"GOENV": "/custom/go/env", "XDG_CONFIG_HOME": "/custom/config", "XDG_CACHE_HOME": "/custom/cache", "GOCACHE": "/custom/gocache"},
			want:   map[string]string{"GOENV": "/custom/go/env", "XDG_CONFIG_HOME": "/custom/config", "XDG_CACHE_HOME": "/custom/cache", "GOCACHE": "/custom/gocache"},
		},
		{
			name:    "core only keeps language toolchain variables",
			policy:  EnvPolicyCoreOnly,
			parent:  map[string]string{"CARGO_HOME": "/home/user/.cargo", "NVM_DIR": "/home/user/.nvm", "RUSTUP_HOME": "/home/user/.rustup", "PYENV_ROOT": "/home/user/.pyenv"},
			present: []string{"CARGO_HOME", "NVM_DIR", "RUSTUP_HOME", "PYENV_ROOT"},
		},
		{
			name:   "default filters sensitive and keeps ordinary parent variables",
			policy: EnvPolicyDefault,
			parent: map[string]string{"DEF_SECRET": "s", "DEF_NORMAL": "ok"},
			absent: []string{"DEF_SECRET"},
			want:   map[string]string{"DEF_NORMAL": "ok"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.parent {
				t.Setenv(k, v)
			}
			var env []string
			if tc.policy == EnvPolicyDefault {
				env = filteredEnv(tc.extras)
			} else {
				env = filteredEnvWithPolicy(tc.policy, tc.extras)
			}
			got := envToMap(env)
			for _, name := range tc.present {
				if _, ok := got[name]; !ok {
					t.Errorf("%s should be present", name)
				}
			}
			for _, name := range tc.absent {
				if _, ok := got[name]; ok {
					t.Errorf("%s should be absent", name)
				}
			}
			for name, want := range tc.want {
				if got[name] != want {
					t.Errorf("%s = %q, want %q", name, got[name], want)
				}
			}
			if tc.wantLen != 0 && len(got) != tc.wantLen {
				t.Errorf("environment carries %d variables, want %d", len(got), tc.wantLen)
			}
		})
	}
}

func TestExecCommand_CoreOnlyEnvPolicyWithExtra(t *testing.T) {
	t.Setenv("EVENER_TEST_MARKER", "should_not_appear")

	env := NewLocalExecutionEnvironment(t.TempDir())
	env.EnvPolicy = EnvPolicyCoreOnly

	extra := map[string]string{"MY_CUSTOM": "hello"}
	res, err := env.ExecCommand(context.Background(), "env", 5000, "", extra)
	if err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	out := res.Stdout
	for _, want := range []string{"PATH=", "HOME=", "MY_CUSTOM=hello"} {
		if !strings.Contains(out, want) {
			t.Errorf("core-only child output should include %q", want)
		}
	}
	if strings.Contains(out, "EVENER_TEST_MARKER=") {
		t.Fatal("core-only child should not include arbitrary parent vars")
	}
}

// --- injectLocalVenvPath -------------------------------------------------

func TestInjectLocalVenvPath_PrependsBin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bin dir name differs on windows")
	}
	root := t.TempDir()
	venvBin := filepath.Join(root, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatal(err)
	}
	env := injectLocalVenvPath([]string{"PATH=/usr/bin"}, []string{root})
	m := envToMap(env)
	if !strings.HasPrefix(m["PATH"], venvBin+string(os.PathListSeparator)) {
		t.Fatalf("venv bin not prepended: PATH=%q", m["PATH"])
	}
}

// A command run from the environment's own root names that root twice.
func TestInjectLocalVenvPath_PrependsARepeatedRootOnce(t *testing.T) {
	root := t.TempDir()
	venvBin := filepath.Join(root, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatal(err)
	}
	env := envToMap(injectLocalVenvPath([]string{"PATH=/usr/bin"}, []string{root, root}))
	if want := venvBin + string(os.PathListSeparator) + "/usr/bin"; env["PATH"] != want {
		t.Fatalf("PATH = %q, want %q", env["PATH"], want)
	}
}

func TestInjectLocalVenvPath_AppendsWhenNoExistingPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bin dir name differs on windows")
	}
	root := t.TempDir()
	venvBin := filepath.Join(root, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatal(err)
	}
	// env with no PATH entry at all: the venv dir becomes the whole PATH.
	env := injectLocalVenvPath([]string{"HOME=/home/x"}, []string{root})
	m := envToMap(env)
	if m["PATH"] != venvBin {
		t.Fatalf("PATH = %q, want %q", m["PATH"], venvBin)
	}
}

func TestInjectLocalVenvPath_EmptyInputsUnchanged(t *testing.T) {
	if got := injectLocalVenvPath(nil, []string{"/x"}); got != nil {
		t.Fatalf("empty env should be unchanged, got %v", got)
	}
	in := []string{"PATH=/usr/bin"}
	if got := injectLocalVenvPath(in, nil); len(got) != 1 || got[0] != "PATH=/usr/bin" {
		t.Fatalf("empty roots should be unchanged, got %v", got)
	}
}

func TestInjectLocalVenvPath_NoVenvUnchanged(t *testing.T) {
	root := t.TempDir() // no .venv/venv dir
	in := []string{"PATH=/usr/bin"}
	got := injectLocalVenvPath(in, []string{root})
	if len(got) != 1 || got[0] != "PATH=/usr/bin" {
		t.Fatalf("root without venv should leave PATH unchanged, got %v", got)
	}
}

func TestInjectLocalVenvPath_DedupesWhenAlreadyPresent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bin dir name differs on windows")
	}
	root := t.TempDir()
	venvBin := filepath.Join(root, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatal(err)
	}
	// PATH already contains the venv bin -> must not be prepended again.
	orig := venvBin + string(os.PathListSeparator) + "/usr/bin"
	got := injectLocalVenvPath([]string{"PATH=" + orig}, []string{root})
	m := envToMap(got)
	if m["PATH"] != orig {
		t.Fatalf("PATH with venv already present should be unchanged: got %q want %q", m["PATH"], orig)
	}
}

// --- fuzzy edit matching -------------------------------------------------

func TestEditFile_FuzzyMultiLineWindow(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	original := "line one\n    indented two\n\tindented three\nline four\n"
	if _, err := env.WriteFile("m.txt", original); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// old_string spans two lines but with normalized (single-space) whitespace.
	old := "indented two\nindented three"
	res, err := env.EditFile("m.txt", old, "REPLACED", false)
	if err != nil {
		t.Fatalf("EditFile multi-line fuzzy: %v", err)
	}
	if !strings.Contains(res, "whitespace normalization") {
		t.Fatalf("expected whitespace-normalization note, got %q", res)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "m.txt"))
	if !strings.Contains(string(b), "REPLACED") {
		t.Fatalf("multi-line fuzzy replacement not applied: %q", string(b))
	}
}

func TestEditFile_GenuinelyAbsent_NoNearest(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("z.txt", "aaaa\nbbbb\ncccc\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := env.EditFile("z.txt", "qqqqqqqqzzzzzzzz", "X", false)
	if err == nil {
		t.Fatal("expected not-found error")
	}
	if strings.Contains(err.Error(), "nearest text") {
		t.Fatalf("should not surface a nearest region for a wholly-dissimilar string: %v", err)
	}
	if !strings.Contains(err.Error(), "old_string not found") {
		t.Fatalf("expected 'old_string not found', got %v", err)
	}
}

func TestEditFile_NonUnique_WithoutReplaceAll(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("dup.txt", "dup\ndup\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := env.EditFile("dup.txt", "dup", "X", false)
	if err == nil || !strings.Contains(err.Error(), "not unique") {
		t.Fatalf("expected 'not unique' error, got %v", err)
	}
}

func TestEditFile_ReplaceAll(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("all.txt", "x\nx\nx\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	res, err := env.EditFile("all.txt", "x", "Y", true)
	if err != nil {
		t.Fatalf("EditFile replaceAll: %v", err)
	}
	if !strings.Contains(res, "3 replacements") {
		t.Fatalf("expected 3 replacements, got %q", res)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "all.txt"))
	if string(b) != "Y\nY\nY\n" {
		t.Fatalf("replaceAll result = %q", string(b))
	}
}

func TestLineSimilarity_Cases(t *testing.T) {
	// Contains-case -> 1.0
	if got := lineSimilarity("the quick brown fox", "quick brown"); got != 1 {
		t.Fatalf("contains case = %v, want 1", got)
	}
	// Empty -> 0
	if got := lineSimilarity("", "abc"); got != 0 {
		t.Fatalf("empty a = %v, want 0", got)
	}
	if got := lineSimilarity("abc", ""); got != 0 {
		t.Fatalf("empty b = %v, want 0", got)
	}
	// Jaccard: {a,b,c} vs {c,d} -> intersection {c}=1, union=4 -> 0.25
	if got := lineSimilarity("a b c", "c d"); got != 0.25 {
		t.Fatalf("jaccard case = %v, want 0.25", got)
	}
	// Fully disjoint -> 0
	if got := lineSimilarity("a b", "c d"); got != 0 {
		t.Fatalf("disjoint case = %v, want 0", got)
	}
}

// --- WriteFile / EditFile fault arms -------------------------------------

// faultOnly returns a schedule that faults exactly operation index k and lets
// every other op proceed. trip() faults when the plan byte % 4 == 0, so 0x01
// is a pass and 0x00 is a fault.
func faultOnly(k int) *fault.Schedule {
	plan := bytes.Repeat([]byte{0x01}, 64)
	plan[k%64] = 0x00
	return fault.FromBytes(plan)
}

// faultFsEnv builds an env over a MemMapFs whose RootDir already exists (created
// before wrapping so the setup ops are not counted by the schedule).
func faultFsEnv(t *testing.T, plan *fault.Schedule, seed map[string]string) *LocalExecutionEnvironment {
	t.Helper()
	base := afero.NewMemMapFs()
	root := "/root"
	if err := base.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range seed {
		if err := afero.WriteFile(base, filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := NewLocalExecutionEnvironment(root).SetFs(fault.FS(base, plan))
	return env
}

func TestWriteFile_FaultArms(t *testing.T) {
	// Over a window of single-op faults, WriteFile must surface an error. The
	// first op is now the dead-anchor guard's Stat(RootDir); the next is
	// MkdirAll and the following ones are the OpenFile/Write of the content
	// write. Faulting any of them must make WriteFile error.
	firstErr := false
	laterErr := false
	for k := range 6 {
		env := faultFsEnv(t, faultOnly(k), nil)
		_, err := env.WriteFile("out.txt", "hello")
		if k == 0 && err != nil {
			firstErr = true
		}
		if k > 0 && err != nil {
			laterErr = true
		}
	}
	if !firstErr {
		t.Fatal("faulting the first op (MkdirAll) should make WriteFile error")
	}
	if !laterErr {
		t.Fatal("faulting a later op (content write) should make WriteFile error")
	}

	// Sanity: with no faults WriteFile succeeds.
	env := faultFsEnv(t, fault.FromBytes(bytes.Repeat([]byte{0x01}, 8)), nil)
	if _, err := env.WriteFile("out.txt", "hello"); err != nil {
		t.Fatalf("fault-free WriteFile should succeed: %v", err)
	}
}

func TestEditFile_ReadFaultAndWriteFault(t *testing.T) {
	// Faulting the first op fails the read; faulting a later op (after the read
	// completes) fails the final write. Both are distinct error branches.
	seed := map[string]string{"e.txt": "needle\n"}

	// Read fault: first op is the ReadFile Open.
	envRead := faultFsEnv(t, faultOnly(0), seed)
	if _, err := envRead.EditFile("e.txt", "needle", "X", false); err == nil {
		t.Fatal("faulting the read op should make EditFile error")
	}

	// Write fault: scan later ops for one where the read succeeds but the write
	// fails. A successful read leaves the file unmodified only if the write also
	// fails, so an error at a later index exercises the final-write branch.
	writeErr := false
	for k := 1; k < 8; k++ {
		env := faultFsEnv(t, faultOnly(k), seed)
		if _, err := env.EditFile("e.txt", "needle", "X", false); err != nil {
			writeErr = true
			break
		}
	}
	if !writeErr {
		t.Fatal("faulting a later op should make EditFile's final write error")
	}
}

func TestResolveWrite_Empty(t *testing.T) {
	env := faultFsEnv(t, nil, nil)
	if _, err := env.WriteFile("", "x"); err == nil || !strings.Contains(err.Error(), "empty path") {
		t.Fatalf("empty path: expected 'empty path' error, got %v", err)
	}
}

// --- ListDirectory -------------------------------------------------------

func TestListDirectory_NonExistentPath(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if _, err := env.ListDirectory("does/not/exist", 1); err == nil {
		t.Fatal("expected error listing a non-existent path")
	}
}

func TestListDirectory_DeepRecursionAndFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink/exec-bit semantics differ on Windows")
	}
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	// Nested three levels deep.
	if _, err := env.WriteFile("l1/l2/l3/leaf.txt", "leaf"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("run.sh", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	ents, err := env.ListDirectory("", 4)
	if err != nil {
		t.Fatalf("ListDirectory: %v", err)
	}
	byName := map[string]DirEntry{}
	for _, e := range ents {
		byName[e.Name] = e
	}
	leaf, ok := byName[filepath.Join("l1", "l2", "l3", "leaf.txt")]
	if !ok {
		t.Fatalf("deep recursion missed leaf; entries: %v", ents)
	}
	if leaf.Size != int64(len("leaf")) {
		t.Fatalf("leaf size = %d, want %d", leaf.Size, len("leaf"))
	}
	if e := byName["run.sh"]; !e.IsExec {
		t.Fatalf("run.sh should be exec: %+v", e)
	}
	if e := byName["link"]; !e.IsSymlink {
		t.Fatalf("link should be symlink: %+v", e)
	}
}

// --- gitpath: DirsFromRootToCwd -----------------------------------------

func TestDirsFromRootToCwd(t *testing.T) {
	sep := string(filepath.Separator)
	root := filepath.Join(sep+"a", "b")

	// cwd == root -> just root.
	if got := DirsFromRootToCwd(root, root); len(got) != 1 || got[0] != filepath.Clean(root) {
		t.Fatalf("cwd==root = %v, want [%s]", got, filepath.Clean(root))
	}

	// Nested cwd -> full chain root..cwd inclusive.
	cwd := filepath.Join(root, "c", "d")
	got := DirsFromRootToCwd(root, cwd)
	want := []string{
		filepath.Clean(root),
		filepath.Join(root, "c"),
		filepath.Join(root, "c", "d"),
	}
	if len(got) != len(want) {
		t.Fatalf("nested chain = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("chain[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// cwd outside root -> just cwd.
	outside := filepath.Join(sep+"a", "x")
	if got := DirsFromRootToCwd(root, outside); len(got) != 1 || got[0] != filepath.Clean(outside) {
		t.Fatalf("outside = %v, want [%s]", got, filepath.Clean(outside))
	}
}

// --- cheap one-liners ----------------------------------------------------

func TestPlatform(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	got := env.Platform()
	// The mapping is total; on this Linux host it must be "linux".
	want := "linux"
	switch runtime.GOOS {
	case "darwin":
		want = "darwin"
	case "windows":
		want = "windows"
	}
	if got != want {
		t.Fatalf("Platform() = %q, want %q", got, want)
	}
}

func TestFileExists(t *testing.T) {
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if err := os.WriteFile(filepath.Join(dir, "here.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !env.FileExists("here.txt") {
		t.Fatal("FileExists should report true for an existing file")
	}
	if env.FileExists("nope.txt") {
		t.Fatal("FileExists should report false for a missing file")
	}
}

func TestDetectImageFormat_MagicBytes(t *testing.T) {
	// No recognized extension: identification is by magic bytes only.
	png := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	if got := detectImageFormat("blob.dat", png); got != "png" {
		t.Fatalf("png magic = %q, want png", got)
	}
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0x00}
	if got := detectImageFormat("blob.dat", jpeg); got != "jpeg" {
		t.Fatalf("jpeg magic = %q, want jpeg", got)
	}
	if got := detectImageFormat("blob.dat", []byte("GIF89a---")); got != "gif" {
		t.Fatalf("gif89a magic = %q, want gif", got)
	}
	if got := detectImageFormat("blob.dat", []byte("GIF87a---")); got != "gif" {
		t.Fatalf("gif87a magic = %q, want gif", got)
	}
	if got := detectImageFormat("blob.dat", []byte("BMbinary")); got != "bmp" {
		t.Fatalf("bmp magic = %q, want bmp", got)
	}
	if got := detectImageFormat("blob.dat", []byte("RIFF\x04\x00\x00\x00WEBP")); got != "webp" {
		t.Fatalf("webp magic = %q, want webp", got)
	}
	for _, data := range [][]byte{{'I', 'I', 0x2a, 0x00}, {'M', 'M', 0x00, 0x2a}} {
		if got := detectImageFormat("blob.dat", data); got != "tiff" {
			t.Fatalf("tiff magic = %q, want tiff", got)
		}
	}
	if got := detectImageFormat("blob.dat", []byte("not an image at all")); got != "" {
		t.Fatalf("non-image = %q, want empty", got)
	}
}

func TestDetectImageFormatDoesNotClassifyUnsupportedImageExtensions(t *testing.T) {
	for _, path := range []string{"drawing.svg", "favicon.ico"} {
		if got := detectImageFormat(path, []byte("unsupported image payload")); got != "" {
			t.Fatalf("detectImageFormat(%q) = %q, want no provider image", path, got)
		}
	}
}

func TestDetectImageFormatRecognizesTIFFExtensions(t *testing.T) {
	for _, path := range []string{"frame.tif", "frame.tiff"} {
		if got := detectImageFormat(path, []byte("short fixture")); got != "tiff" {
			t.Fatalf("detectImageFormat(%q) = %q, want tiff", path, got)
		}
	}
}

func TestDetectImageFormat(t *testing.T) {
	tests := []struct {
		name string
		path string
		data []byte
		want string
	}{
		{name: "png magic bytes", path: "blob.dat", data: []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, want: "png"},
		{name: "jpeg magic bytes", path: "blob.dat", data: []byte{0xFF, 0xD8, 0xFF, 0x00}, want: "jpeg"},
		{name: "gif89a magic bytes", path: "blob.dat", data: []byte("GIF89a---"), want: "gif"},
		{name: "gif87a magic bytes", path: "blob.dat", data: []byte("GIF87a---"), want: "gif"},
		{name: "bmp magic bytes", path: "blob.dat", data: []byte("BMbinary"), want: "bmp"},
		{name: "webp magic bytes", path: "blob.dat", data: []byte("RIFF\x04\x00\x00\x00WEBP"), want: "webp"},
		{name: "tiff little-endian magic bytes", path: "blob.dat", data: []byte{'I', 'I', 0x2a, 0x00}, want: "tiff"},
		{name: "tiff big-endian magic bytes", path: "blob.dat", data: []byte{'M', 'M', 0x00, 0x2a}, want: "tiff"},
		{name: "non-image payload", path: "blob.dat", data: []byte("not an image at all"), want: ""},
		{name: "unsupported svg extension", path: "drawing.svg", data: []byte("unsupported image payload"), want: ""},
		{name: "unsupported ico extension", path: "favicon.ico", data: []byte("unsupported image payload"), want: ""},
		{name: "tif extension", path: "frame.tif", data: []byte("short fixture"), want: "tiff"},
		{name: "tiff extension", path: "frame.tiff", data: []byte("short fixture"), want: "tiff"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectImageFormat(tc.path, tc.data); got != tc.want {
				t.Fatalf("detectImageFormat(%q, %q) = %q, want %q", tc.path, tc.data, got, tc.want)
			}
		})
	}
}

func TestShellEscape(t *testing.T) {
	if got := ShellEscapeArgs(""); got != "''" {
		t.Fatalf("empty = %q, want ''", got)
	}
	if got := ShellEscapeArgs("plainword"); got != "plainword" {
		t.Fatalf("plain word = %q, want plainword", got)
	}
	if got := ShellEscapeArgs("a b"); got != "'a b'" {
		t.Fatalf("spaced = %q, want 'a b'", got)
	}
	// A word containing a single quote uses the POSIX '\'' splice.
	if got := ShellEscapeArgs("it's"); got != `'it'\''s'` {
		t.Fatalf("single-quote = %q, want %q", got, `'it'\''s'`)
	}
	for _, pattern := range []string{"file?name", "file[name]", "file{one,two}", "~user", "#comment"} {
		if got := ShellEscapeArgs(pattern); got == pattern {
			t.Fatalf("shell glob/comment syntax was left unquoted: %q", pattern)
		}
	}
}
