package migrate

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

func TestIsOldProvidersSchema(t *testing.T) {
	if !isOldProvidersSchema([]byte("[instances.kimi]\ntype = \"kimi\"\n")) {
		t.Fatal("old-schema file must be detected")
	}
	if isOldProvidersSchema([]byte("schema = 2\n\n[providers.openai]\n")) {
		t.Fatal("new-schema file must not be detected as old")
	}
	if isOldProvidersSchema([]byte("not toml at all = = =")) {
		t.Fatal("unparseable file is not convertible")
	}
}

func TestConvertOldConfig_MapsTypesAndDefault(t *testing.T) {
	src := []byte(`default = "kimi"

[instances.kimi]
type = "kimi"

[instances.glm]
type = "glm"

[instances.km]
type = "kimi-anthropic"

[instances.ora]
type = "openrouter-anthropic"

[instances.lunaroute]
type = "openai"
api_style = "chat-completions"
base_url = "http://localhost:8892/v1"

[instances.openrouter]
type = "openrouter"
`)
	out, _, err := convertProvidersConfig(src)
	if err != nil {
		t.Fatal(err)
	}
	l, err := registry.ParseConfig(out)
	if err != nil {
		t.Fatalf("converted file must load through the real parser: %v\n%s", err, out)
	}
	if l.Default != "kimi" {
		t.Fatalf("default = %q, want kimi", l.Default)
	}
	want := map[string]struct{ base, protocol, baseURL string }{
		"kimi":       {base: "moonshotai"},
		"glm":        {base: "zai"},
		"km":         {base: "kimi-for-coding"},
		"ora":        {base: "openrouter", protocol: "anthropic"},
		"lunaroute":  {base: "openai", protocol: "openai-chat", baseURL: "http://localhost:8892/v1"},
		"openrouter": {}, // name is already the registry id: no base needed
	}
	for name, w := range want {
		p, ok := l.Providers[name]
		if !ok {
			t.Fatalf("instance %q missing from converted config", name)
		}
		if p.Base != w.base || p.Protocol != w.protocol || p.Transport.BaseURL != w.baseURL {
			t.Fatalf("%s: base=%q protocol=%q base_url=%q, want %+v", name, p.Base, p.Protocol, p.Transport.BaseURL, w)
		}
	}
}

func TestConvertOldConfig_CredentialForms(t *testing.T) {
	src := []byte(`[instances.gw]
type = "openrouter"
api_key = "$MY_GATEWAY_KEY"

[instances.lit]
type = "openrouter"
api_key = "sk-or-literal"

[instances.anthropic]
type = "anthropic"
base_url = "https://gw.example.com/anthropic"

[instances.hdr]
type = "openrouter"
headers = { "X-Route" = "a" }
credential_headers = { "X-Secret" = "$SECRET_VAR" }
`)
	out, _, err := convertProvidersConfig(src)
	if err != nil {
		t.Fatal(err)
	}
	l, err := registry.ParseConfig(out)
	if err != nil {
		t.Fatalf("converted file must load: %v\n%s", err, out)
	}
	if got := l.Providers["gw"].APIKeyEnv; len(got) != 1 || got[0] != "MY_GATEWAY_KEY" {
		t.Fatalf("gw api_key_env = %v, want [MY_GATEWAY_KEY]", got)
	}
	if got := l.Providers["lit"].APIKey; got != "sk-or-literal" {
		t.Fatalf("lit api_key = %q, want the literal carried", got)
	}
	// The old schema let a vendor instance with base_url inherit the vendor
	// key; the registry deliberately does not, so the converter writes the
	// standard variable explicitly.
	if got := l.Providers["anthropic"].APIKeyEnv; len(got) != 1 || got[0] != "ANTHROPIC_API_KEY" {
		t.Fatalf("anthropic api_key_env = %v, want [ANTHROPIC_API_KEY]", got)
	}
	if got := l.Providers["hdr"].Headers["X-Route"]; got != "a" {
		t.Fatalf("headers must carry: %v", l.Providers["hdr"].Headers)
	}
	if got := l.Providers["hdr"].CredentialHeaders["X-Secret"]; got != "$SECRET_VAR" {
		t.Fatalf("credential_headers must carry: %v", l.Providers["hdr"].CredentialHeaders)
	}
}

func TestConvertOldConfig_DropsCompatQuirksModelsWithNote(t *testing.T) {
	src := []byte(`[instances.kimi]
type = "kimi"
quirks = "kimi"

[instances.kimi.compat]
thinking_format = "openrouter"

[instances.kimi.models."kimi-k3"]
context_window = 262144
`)
	out, notes, err := convertProvidersConfig(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.ParseConfig(out); err != nil {
		t.Fatalf("converted file must load: %v\n%s", err, out)
	}
	var comments []string
	for line := range strings.Lines(string(out)) {
		if strings.HasPrefix(line, "#") {
			comments = append(comments, line)
		}
	}
	for _, dropped := range []string{"quirks", "compat", "models"} {
		if !slices.ContainsFunc(comments, func(c string) bool { return strings.Contains(c, dropped) }) {
			t.Fatalf("dropped %q must be recorded as a comment:\n%s", dropped, out)
		}
	}
	if len(notes) != 3 {
		t.Fatalf("notes = %q, want one per dropped field", notes)
	}
}

func TestConvertOldConfig_WritesExplicitDefault(t *testing.T) {
	src := []byte("[instances.zeta]\ntype = \"openrouter\"\n\n[instances.alpha]\ntype = \"ollama\"\n")
	out, _, err := convertProvidersConfig(src)
	if err != nil {
		t.Fatal(err)
	}
	l, err := registry.ParseConfig(out)
	if err != nil {
		t.Fatalf("converted file must load: %v\n%s", err, out)
	}
	// The old loader picked the first sorted instance name when the file set
	// no default; the ranking rule changed, so the converter pins the old pick.
	if l.Default != "alpha" {
		t.Fatalf("default = %q, want alpha (old sorted-name pick made explicit)", l.Default)
	}
}

func TestConvertOldConfig_OutputDeclaresSchemaTwo(t *testing.T) {
	out, _, err := convertProvidersConfig([]byte("[instances.ollama]\ntype = \"ollama\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "schema = 2") {
		t.Fatalf("converted file must declare schema = 2:\n%s", out)
	}
}

func TestExecuteConvertsOldProvidersConfig(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "evener")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "providers.toml")
	src := []byte("default = \"kimi\"\n\n[instances.kimi]\ntype = \"kimi\"\n")
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := execute(baseOpts(home, t.TempDir()), &stdout, &stderr); code != 0 {
		t.Fatalf("code = %d; stderr = %q", code, stderr.String())
	}
	converted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	l, err := registry.ParseConfig(converted)
	if err != nil {
		t.Fatalf("providers.toml must be converted in place: %v\n%s", err, converted)
	}
	if l.Providers["kimi"].Base != "moonshotai" {
		t.Fatalf("converted kimi base = %q", l.Providers["kimi"].Base)
	}
	backup, err := os.ReadFile(path + ".pre-registry")
	if err != nil {
		t.Fatalf("original must be backed up beside the file: %v", err)
	}
	if !bytes.Equal(backup, src) {
		t.Fatalf("backup must hold the original bytes")
	}
	if !strings.Contains(stdout.String(), "providers.toml") {
		t.Fatalf("report must mention the conversion:\n%s", stdout.String())
	}
}

func TestExecuteConvertDoesNotFollowSymlinkPlantedAtTempName(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "evener")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "providers.toml")
	src := []byte("default = \"kimi\"\n\n[instances.kimi]\ntype = \"kimi\"\n")
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(home, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path+".tmp"); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := execute(baseOpts(home, t.TempDir()), &stdout, &stderr); code != 0 {
		t.Fatalf("code = %d; stderr = %q", code, stderr.String())
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched" {
		t.Fatalf("conversion followed the planted symlink: victim = %q", got)
	}
	converted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.ParseConfig(converted); err != nil {
		t.Fatalf("providers.toml must still be converted: %v", err)
	}
}

// providers.toml can carry literal API keys, so the conversion keeps the mode
// the user gave the file instead of widening it.
func TestExecuteConvertKeepsProvidersConfigMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not POSIX permission bits on windows")
	}
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "evener")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "providers.toml")
	src := []byte("default = \"kimi\"\n\n[instances.kimi]\ntype = \"kimi\"\napi_key = \"literal\"\n")
	if err := os.WriteFile(path, src, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute(baseOpts(home, t.TempDir()), &stdout, &stderr); code != 0 {
		t.Fatalf("code = %d; stderr = %q", code, stderr.String())
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("converted mode = %v, want the original 0600", info.Mode().Perm())
	}
}

func TestExecuteDryRunLeavesOldProvidersConfig(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "evener")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "providers.toml")
	src := []byte("[instances.kimi]\ntype = \"kimi\"\n")
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}

	opts := baseOpts(home, t.TempDir())
	opts.dryRun = true
	var stdout, stderr bytes.Buffer
	if code := execute(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("code = %d; stderr = %q", code, stderr.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, src) {
		t.Fatal("dry-run must not touch the file")
	}
	if !strings.Contains(stdout.String(), "providers.toml") {
		t.Fatalf("dry-run must announce the pending conversion:\n%s", stdout.String())
	}
}

func TestExecuteSkipsNewSchemaProvidersConfig(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "evener")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "providers.toml")
	src := []byte("schema = 2\n\n[providers.openai]\n")
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := execute(baseOpts(home, t.TempDir()), &stdout, &stderr); code != 0 {
		t.Fatalf("code = %d; stderr = %q", code, stderr.String())
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, src) {
		t.Fatal("a new-schema file is not to be rewritten")
	}
	if _, err := os.Stat(path + ".pre-registry"); !os.IsNotExist(err) {
		t.Fatal("no backup may appear for a new-schema file")
	}
}

func TestConvertOldConfig_KimiCodingEndpointMapsToKimiForCoding(t *testing.T) {
	// An old type = "kimi" instance pointed at the coding endpoint is the
	// coding plan, whatever its type said: kimi-for-coding, KIMI_API_KEY.
	src := []byte("[instances.kimi]\ntype = \"kimi\"\nbase_url = \"https://api.kimi.com/coding/v1\"\n")
	out, _, err := convertProvidersConfig(src)
	if err != nil {
		t.Fatal(err)
	}
	l, err := registry.ParseConfig(out)
	if err != nil {
		t.Fatalf("converted file must load: %v\n%s", err, out)
	}
	p := l.Providers["kimi"]
	if p.Base != "kimi-for-coding" {
		t.Fatalf("base = %q, want kimi-for-coding", p.Base)
	}
	if len(p.APIKeyEnv) != 1 || p.APIKeyEnv[0] != "KIMI_API_KEY" {
		t.Fatalf("api_key_env = %v, want [KIMI_API_KEY]", p.APIKeyEnv)
	}
}

func TestConvertOldConfig_OpenAICompatGatewayGetsNoInjectedKey(t *testing.T) {
	// Old openai + chat-completions + base_url was the "openai-compatible"
	// family: it inherited no vendor key, so the converter must not invent one.
	src := []byte("[instances.gw]\ntype = \"openai\"\napi_style = \"chat-completions\"\nbase_url = \"http://localhost:8892/v1\"\n")
	out, notes, err := convertProvidersConfig(src)
	if err != nil {
		t.Fatal(err)
	}
	l, err := registry.ParseConfig(out)
	if err != nil {
		t.Fatalf("converted file must load: %v\n%s", err, out)
	}
	if got := l.Providers["gw"].APIKeyEnv; len(got) != 0 {
		t.Fatalf("api_key_env = %v, want none injected", got)
	}
	found := false
	for _, n := range notes {
		if strings.Contains(n, "gw") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the credential question must surface as a note: %v", notes)
	}
}

func TestExecuteProvidersConfigCases(t *testing.T) {
	tests := []struct {
		name        string
		src         string
		mode        os.FileMode
		skipWindows bool
		prepare     func(t *testing.T, home, path string)
		dryRun      bool
		check       func(t *testing.T, home, path string, src []byte, stdout string)
	}{
		{
			name: "converts old providers config",
			src:  "default = \"kimi\"\n\n[instances.kimi]\ntype = \"kimi\"\n",
			mode: 0o644,
			check: func(t *testing.T, _, path string, src []byte, stdout string) {
				converted, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				l, err := registry.ParseConfig(converted)
				if err != nil {
					t.Fatalf("providers.toml must be converted in place: %v\n%s", err, converted)
				}
				if l.Providers["kimi"].Base != "moonshotai" {
					t.Fatalf("converted kimi base = %q", l.Providers["kimi"].Base)
				}
				backup, err := os.ReadFile(path + ".pre-registry")
				if err != nil {
					t.Fatalf("original must be backed up beside the file: %v", err)
				}
				if !bytes.Equal(backup, src) {
					t.Fatalf("backup must hold the original bytes")
				}
				if !strings.Contains(stdout, "providers.toml") {
					t.Fatalf("report must mention the conversion:\n%s", stdout)
				}
			},
		},
		{
			name: "does not follow planted symlink",
			src:  "default = \"kimi\"\n\n[instances.kimi]\ntype = \"kimi\"\n",
			mode: 0o644,
			prepare: func(t *testing.T, home, path string) {
				victim := filepath.Join(home, "victim")
				if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(victim, path+".tmp"); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, home, path string, _ []byte, _ string) {
				if got, _ := os.ReadFile(filepath.Join(home, "victim")); string(got) != "untouched" {
					t.Fatalf("conversion followed the planted symlink: victim = %q", got)
				}
				converted, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := registry.ParseConfig(converted); err != nil {
					t.Fatalf("providers.toml must still be converted: %v", err)
				}
			},
		},
		{
			name:        "keeps providers config mode",
			src:         "default = \"kimi\"\n\n[instances.kimi]\ntype = \"kimi\"\napi_key = \"literal\"\n",
			mode:        0o600,
			skipWindows: true,
			check: func(t *testing.T, _, path string, _ []byte, _ string) {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Fatalf("converted mode = %v, want the original 0600", info.Mode().Perm())
				}
			},
		},
		{
			name:   "dry run leaves old providers config",
			src:    "[instances.kimi]\ntype = \"kimi\"\n",
			mode:   0o644,
			dryRun: true,
			check: func(t *testing.T, _, path string, src []byte, stdout string) {
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(after, src) {
					t.Fatal("dry-run must not touch the file")
				}
				if !strings.Contains(stdout, "providers.toml") {
					t.Fatalf("dry-run must announce the pending conversion:\n%s", stdout)
				}
			},
		},
		{
			name: "skips new schema providers config",
			src:  "schema = 2\n\n[providers.openai]\n",
			mode: 0o644,
			check: func(t *testing.T, _, path string, src []byte, _ string) {
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(after, src) {
					t.Fatal("a new-schema file is not to be rewritten")
				}
				if _, err := os.Stat(path + ".pre-registry"); !os.IsNotExist(err) {
					t.Fatal("no backup may appear for a new-schema file")
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipWindows && runtime.GOOS == "windows" {
				t.Skip("file modes are not POSIX permission bits on windows")
			}
			home := t.TempDir()
			dir := filepath.Join(home, ".config", "evener")
			makeTestDir(t, dir)
			path := filepath.Join(dir, "providers.toml")
			src := []byte(tt.src)
			if err := os.WriteFile(path, src, tt.mode); err != nil {
				t.Fatal(err)
			}
			if tt.prepare != nil {
				tt.prepare(t, home, path)
			}
			opts := baseOpts(home, t.TempDir())
			opts.dryRun = tt.dryRun
			var stdout, stderr bytes.Buffer
			if code := execute(opts, &stdout, &stderr); code != 0 {
				t.Fatalf("code = %d; stderr = %q", code, stderr.String())
			}
			tt.check(t, home, path, src, stdout.String())
		})
	}
}
