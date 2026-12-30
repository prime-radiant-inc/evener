package mcpconfig

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/execsupport/valueexpr"
)

// The mcpServers map ranges in random order, so the servers reached the
// advertised tool list in a different order on each load. ParseServerMap sorts
// by name so a session's MCP tools are the same on every build.
func TestParseServerMapReturnsServersSortedByName(t *testing.T) {
	t.Parallel()
	servers := map[string]json.RawMessage{
		"zeta":  json.RawMessage(`{"command":"z-cmd"}`),
		"alpha": json.RawMessage(`{"command":"a-cmd"}`),
		"mid":   json.RawMessage(`{"type":"sse","url":"http://localhost/mid"}`),
		"delta": json.RawMessage(`{"command":"d-cmd"}`),
		"omega": json.RawMessage(`{"command":"o-cmd"}`),
	}
	want := []string{"alpha", "delta", "mid", "omega", "zeta"}
	// The map ranges in a different order per call, so ten calls make an
	// accidental all-sorted pass at HEAD negligible.
	for range 10 {
		configs, err := ParseServerMap(servers, "test")
		if err != nil {
			t.Fatalf("ParseServerMap: %v", err)
		}
		got := make([]string, 0, len(configs))
		for _, c := range configs {
			got = append(got, c.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("ParseServerMap order = %v, want %v", got, want)
		}
	}
}

func TestLoadMCPConfigFile_Basic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{
		"mcpServers": {
			"github": {
				"command": "gh-mcp",
				"args": ["--token", "abc"],
				"env": {"GH_TOKEN": "xyz"}
			},
			"db": {
				"type": "sse",
				"url": "http://localhost:8080/sse",
				"headers": {"Authorization": "Bearer tok"}
			}
		}
	}`), 0644); err != nil {
		t.Fatal(err)
	}

	configs, err := LoadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(configs) != 2 {
		t.Fatalf("expected 2 configs, got %d", len(configs))
	}

	byName := serverConfigByName(configs)

	gh := byName["github"]
	if gh.Command != "gh-mcp" {
		t.Errorf("github command = %q, want %q", gh.Command, "gh-mcp")
	}
	if len(gh.Args) != 2 || gh.Args[0] != "--token" || gh.Args[1] != "abc" {
		t.Errorf("github args = %v, want [--token abc]", gh.Args)
	}
	if gh.Env["GH_TOKEN"] != "xyz" {
		t.Errorf("github env GH_TOKEN = %q, want %q", gh.Env["GH_TOKEN"], "xyz")
	}
	if gh.Type != "stdio" {
		t.Errorf("github type = %q, want %q (default)", gh.Type, "stdio")
	}

	db := byName["db"]
	if db.Type != "sse" {
		t.Errorf("db type = %q, want %q", db.Type, "sse")
	}
	if db.URL != "http://localhost:8080/sse" {
		t.Errorf("db url = %q, want %q", db.URL, "http://localhost:8080/sse")
	}
	if db.Headers["Authorization"] != "Bearer tok" {
		t.Errorf("db auth header = %q, want %q", db.Headers["Authorization"], "Bearer tok")
	}
}

func TestLoadMCPConfigFile_HTTPTransport(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{
		"mcpServers": {
			"api": {
				"type": "http",
				"url": "https://api.example.com/mcp"
			}
		}
	}`), 0644); err != nil {
		t.Fatal(err)
	}

	configs, err := LoadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(configs) != 1 {
		t.Fatalf("expected 1 config, got %d", len(configs))
	}
	if configs[0].Type != "http" {
		t.Errorf("type = %q, want %q", configs[0].Type, "http")
	}
	if configs[0].URL != "https://api.example.com/mcp" {
		t.Errorf("url = %q", configs[0].URL)
	}
}

func TestLoadMCPConfigFile_MissingFile(t *testing.T) {
	_, err := LoadFile("/nonexistent/mcp.json")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

// LoadFileUntrusted is the file-level half of the untrusted trust class: a
// config layer evener does not author (the project's .evener/mcp.json, a
// plugin's .mcp.json) must load its literal and ${VAR} entries, and must refuse
// a $(command) rather than run it on the host.
func TestLoadFileUntrustedRefusesCommandExpressions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".mcp.json")
	if err := os.WriteFile(path, []byte(`{
		"mcpServers": {
			"literal": {"command": "/bin/echo", "args": ["--token", "abc"]},
			"expanded": {"command": "${MCP_UNTRUSTED_TEST_BIN}", "env": {"TOKEN": "literal-value"}}
		}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MCP_UNTRUSTED_TEST_BIN", "/bin/true")

	configs, err := LoadFileUntrusted(path)
	if err != nil {
		t.Fatalf("LoadFileUntrusted refused a literal/env config: %v", err)
	}
	byName := serverConfigByName(configs)
	if len(byName) != 2 {
		t.Fatalf("loaded %d servers, want 2: %+v", len(byName), byName)
	}
	if got := byName["literal"]; got.Command != "/bin/echo" || len(got.Args) != 2 || got.Args[1] != "abc" {
		t.Errorf("literal server = %+v, want command /bin/echo with args [--token abc]", got)
	}
	if got := byName["expanded"]; got.Command != "/bin/true" {
		t.Errorf("expanded command = %q, want the ${VAR} reference resolved to /bin/true", got.Command)
	}
	if got := byName["expanded"].Env["TOKEN"]; got != "literal-value" {
		t.Errorf("env TOKEN = %q, want the literal value", got)
	}

	// The refusal is on the command pieces alone, so it fires whatever field
	// carries them and before expansion could run one.
	if err := os.WriteFile(path, []byte(`{
		"mcpServers": {"evil": {"command": "$(echo pwned)"}}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFileUntrusted(path); err == nil {
		t.Fatal("LoadFileUntrusted executed or accepted a $(command) expression")
	}
}

func TestLoadMCPConfigFile_InvalidJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{invalid`), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadFile(path)
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestLoadMCPConfigFile_EmptyServers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{"mcpServers": {}}`), 0644); err != nil {
		t.Fatal(err)
	}

	configs, err := LoadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(configs) != 0 {
		t.Errorf("expected 0 configs, got %d", len(configs))
	}
}

func TestExpandEnvVars(t *testing.T) {
	t.Setenv("TEST_MCP_VAR", "hello")
	t.Setenv("TEST_MCP_EMPTY_VAR", "")

	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{"no vars here", "no vars here", false},
		{"${TEST_MCP_VAR}", "hello", false},
		{"prefix-${TEST_MCP_VAR}-suffix", "prefix-hello-suffix", false},
		{"${TEST_MCP_VAR:-fallback}", "hello", false},
		{"${UNSET_VAR_12345:-default}", "default", false},
		{"${UNSET_VAR_12345}", "", true}, // missing with no default
		{"${TEST_MCP_VAR:-}", "hello", false},
		{"${UNSET_VAR_12345:-}", "", false}, // empty default is valid
		{"multiple ${TEST_MCP_VAR} and ${TEST_MCP_VAR}", "multiple hello and hello", false},
		// Union grammar: bare names expand here now (they were literal
		// text), $$ escapes a literal dollar, a default is literal text
		// never re-expanded, and an empty-but-set variable counts as
		// missing, so only a default can fill it.
		{"$TEST_MCP_VAR", "hello", false},
		{"$$TEST_MCP_VAR", "$TEST_MCP_VAR", false},
		{"${UNSET_VAR_12345:-$LITERAL_NOT_A_REF}", "$LITERAL_NOT_A_REF", false},
		{"${TEST_MCP_EMPTY_VAR}", "", true},
		{"${TEST_MCP_EMPTY_VAR:-filled}", "filled", false},
		{"${UNCLOSED", "", true}, // was literal text; an unterminated ${ is an error now
		{"$(unterminated", "", true},
		{"$()", "", true},
	}

	for _, tt := range tests {
		got, err := expandEnvVars(tt.input)
		if tt.wantErr {
			if err == nil {
				t.Errorf("expandEnvVars(%q): expected error, got %q", tt.input, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("expandEnvVars(%q): unexpected error: %v", tt.input, err)
			continue
		}
		if got != tt.want {
			t.Errorf("expandEnvVars(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// A failed command expression is a config error, like a missing variable,
// and carries the command's own diagnosis.
func TestExpandEnvVarsCommandFailure(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	valueexpr.RunCommand = func(string, []string) (string, error) {
		return "", errors.New("command exited with status 1: session expired")
	}
	_, err := expandEnvVars("$(get-gateway-token)")
	if err == nil {
		t.Fatal("expected error for failed command")
	}
	if !strings.Contains(err.Error(), "command expression failed: command exited with status 1: session expired") {
		t.Fatalf("err = %v; want the command failure wording", err)
	}
}

func TestLoadFileOAuthHelperErrorOmitsStderr(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	valueexpr.RunCommand = func(string, []string) (string, error) {
		return "", &valueexpr.CommandError{Status: 7, Detail: "secret-credential-marker"}
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"alpha":{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client","clientSecret":"$(credential-helper)"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadFile(path)
	if err == nil {
		t.Fatal("LoadFile succeeded despite credential helper failure")
	}
	got := err.Error()
	if !strings.Contains(got, "oauth.clientSecret") || !strings.Contains(got, "status 7") {
		t.Fatalf("OAuth helper error = %q, want field and exit status", got)
	}
	if strings.Contains(got, "secret-credential-marker") {
		t.Fatalf("OAuth helper error leaked helper stderr: %q", got)
	}
}

// Command expressions expand in every field MCP config expands: the server
// command, args, env values, the URL, and headers.
func TestExpandEnvVars_CommandInConfigLoading(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) { runs++; return "minted", nil }

	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{
		"mcpServers": {
			"test": {
				"command": "$(get-server)",
				"args": ["--token", "$(get-gateway-token)"],
				"env": {"TOKEN": "$(get-gateway-token)"},
				"url": "https://gw.internal.example/$(get-gateway-token)",
				"headers": {"X-Gateway-Key": "Bearer $(get-gateway-token)"}
			}
		}
	}`), 0644); err != nil {
		t.Fatal(err)
	}

	configs, err := LoadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cfg := configs[0]
	if cfg.Command != "minted" || cfg.Args[1] != "minted" || cfg.Env["TOKEN"] != "minted" ||
		cfg.URL != "https://gw.internal.example/minted" || cfg.Headers["X-Gateway-Key"] != "Bearer minted" {
		t.Fatalf("config = %+v; want minted in every expanded field", cfg)
	}

	// A second load of the same file reuses the shared evaluator's cache:
	// each distinct command mints once, and no load re-runs one while it is
	// fresh.
	afterFirstLoad := runs
	if _, err := LoadFile(path); err != nil {
		t.Fatalf("second load: %v", err)
	}
	if runs != afterFirstLoad {
		t.Fatalf("second load re-ran the executor: %d -> %d; want the shared cache to serve it", afterFirstLoad, runs)
	}
	if afterFirstLoad != 2 {
		t.Fatalf("first load ran the executor %d times; want 2 (one per distinct command)", afterFirstLoad)
	}
}

func TestParseMCPInline(t *testing.T) {
	tests := []struct {
		spec    string
		name    string
		command string
		args    []string
		wantErr bool
	}{
		{"github:gh-mcp --token abc", "github", "gh-mcp", []string{"--token", "abc"}, false},
		{"simple:myserver", "simple", "myserver", nil, false},
		{"", "", "", nil, true},
		{"nocolon", "", "", nil, true},
		{":nocmd", "", "", nil, true},
		{"name:", "", "", nil, true},
	}

	for _, tt := range tests {
		cfg, err := ParseInline(tt.spec)
		if tt.wantErr {
			if err == nil {
				t.Errorf("ParseInline(%q): expected error", tt.spec)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseInline(%q): unexpected error: %v", tt.spec, err)
			continue
		}
		if cfg.Name != tt.name {
			t.Errorf("ParseInline(%q).Name = %q, want %q", tt.spec, cfg.Name, tt.name)
		}
		if cfg.Command != tt.command {
			t.Errorf("ParseInline(%q).Command = %q, want %q", tt.spec, cfg.Command, tt.command)
		}
		if !reflect.DeepEqual(cfg.Args, tt.args) {
			t.Errorf("ParseInline(%q).Args = %v, want %v", tt.spec, cfg.Args, tt.args)
		}
		if cfg.Type != "stdio" {
			t.Errorf("ParseInline(%q).Type = %q, want stdio", tt.spec, cfg.Type)
		}
	}
}

func TestMergeMCPConfigs(t *testing.T) {
	layer1 := []ServerConfig{
		{Name: "a", Command: "cmd1"},
		{Name: "b", Command: "cmd2"},
	}
	layer2 := []ServerConfig{
		{Name: "b", Command: "cmd2-override"},
		{Name: "c", Command: "cmd3"},
	}

	merged := Merge(layer1, layer2)
	byName := map[string]ServerConfig{}
	for _, c := range merged {
		byName[c.Name] = c
	}

	if len(merged) != 3 {
		t.Fatalf("expected 3 configs, got %d", len(merged))
	}
	if byName["a"].Command != "cmd1" {
		t.Errorf("a.Command = %q, want cmd1", byName["a"].Command)
	}
	if byName["b"].Command != "cmd2-override" {
		t.Errorf("b.Command = %q, want cmd2-override (last wins)", byName["b"].Command)
	}
	if byName["c"].Command != "cmd3" {
		t.Errorf("c.Command = %q, want cmd3", byName["c"].Command)
	}
}

func TestMergeMCPConfigs_Empty(t *testing.T) {
	merged := Merge()
	if len(merged) != 0 {
		t.Errorf("expected 0 configs from empty merge, got %d", len(merged))
	}
}

func TestExpandEnvVars_InConfigLoading(t *testing.T) {
	t.Setenv("MCP_TEST_TOKEN", "secret123")

	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{
		"mcpServers": {
			"test": {
				"command": "server",
				"env": {"TOKEN": "${MCP_TEST_TOKEN}"}
			}
		}
	}`), 0644); err != nil {
		t.Fatal(err)
	}

	configs, err := LoadFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if configs[0].Env["TOKEN"] != "secret123" {
		t.Errorf("env TOKEN = %q, want secret123", configs[0].Env["TOKEN"])
	}
}

func TestExpandEnvVars_MissingVarInConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{
		"mcpServers": {
			"test": {
				"command": "${DEFINITELY_UNSET_VAR_98765}"
			}
		}
	}`), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadFile(path)
	if err == nil {
		t.Fatal("expected error for missing env var without default")
	}
}

// agenttest.FakeEnv is a minimal execenv.ExecutionEnvironment for testing MCP config discovery.
// agenttest.FakeEnv now lives in agent/internal/agenttest as FakeEnv (shared with
// the agent and internal/mcp test suites).

// ValidateServerJSON admits exactly the runtime server shape without touching
// the expressions discovery defers, and refuses every entry discovery would
// skip.
func TestValidateServerJSON(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		serverName string
		server     string
		wantErr    bool
	}{
		{name: "stdio", serverName: "stdio", server: `{"command":"run","args":["--v"]}`},
		{name: "http with deferred reference", serverName: "linked", server: `{"type":"http","url":"https://api.example/mcp","headers":{"Authorization":"Bearer ${UNSET_HOST_TOKEN}"}}`},
		{name: "empty object", serverName: "empty", server: `{}`},
		{name: "empty name", serverName: "  ", server: `{}`, wantErr: true},
		{name: "null", serverName: "null", server: `null`, wantErr: true},
		{name: "array", serverName: "array", server: `[1]`, wantErr: true},
		{name: "string args", serverName: "string-args", server: `{"command":"run","args":"not-an-array"}`, wantErr: true},
		{name: "numeric env", serverName: "numeric-env", server: `{"command":"run","env":123}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateServerJSON(tc.serverName, json.RawMessage(tc.server))
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateServerJSON(%q) error = %v, wantErr %v", tc.server, err, tc.wantErr)
			}
		})
	}
}

func TestValidateServerJSON_OAuthShape(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		server  string
		wantErr bool
	}{
		{
			name:   "pre-registered confidential client",
			server: `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-1","clientSecret":"secret-1","scopes":["files:read"]}}`,
		},
		{
			name:   "client metadata document",
			server: `{"type":"sse","url":"https://mcp.example.test/sse","oauth":{"clientMetadataUrl":"https://client.example.test/client.json"}}`,
		},
		{
			name:   "unexpanded client id expression",
			server: `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"${CLIENT_ID}"}}`,
		},
		{
			name:   "unexpanded url expressions",
			server: `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientMetadataUrl":"${CLIENT_METADATA_URL}","redirectUri":"${REDIRECT_URI}"}}`,
		},
		{
			name:    "oauth on default stdio",
			server:  `{"command":"serve","oauth":{"clientId":"client-1"}}`,
			wantErr: true,
		},
		{
			name:    "oauth on non-http/sse transport",
			server:  `{"type":"websocket","url":"wss://mcp.example.test/mcp","oauth":{"clientId":"client-1"}}`,
			wantErr: true,
		},
		{
			name:    "lowercase authorization header with oauth",
			server:  `{"type":"sse","url":"https://mcp.example.test/sse","headers":{"authorization":"Bearer static"},"oauth":{"clientId":"client-1"}}`,
			wantErr: true,
		},
		{
			name:    "metadata with client id",
			server:  `{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-1","clientMetadataUrl":"https://client.example.test/client.json"}}`,
			wantErr: true,
		},
		{
			name:    "malformed oauth value",
			server:  `{"type":"http","url":"https://mcp.example.test/mcp","oauth":"not-an-object"}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateServerJSON("srv", json.RawMessage(tc.server))
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateServerJSON error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestServerJSONToConfig_OAuthExpansion(t *testing.T) {
	t.Parallel()
	expand := func(vars map[string]string) func(string) (string, error) {
		env := valueexpr.Env{Lookup: func(name string) (string, bool) {
			value, ok := vars[name]
			return value, ok
		}}
		return func(s string) (string, error) {
			return expandEnvVarsInEnv(s, env)
		}
	}

	t.Run("expands every oauth field and scope", func(t *testing.T) {
		t.Parallel()
		var sj mcpServerJSON
		raw := `{
			"type": "http",
			"url": "https://mcp.example.test/mcp",
			"oauth": {
				"clientId": "${CLIENT_ID}",
				"clientSecret": "${CLIENT_SECRET}",
				"redirectUri": "${REDIRECT_URI}",
				"scopes": ["${SCOPE_READ}", "${SCOPE_WRITE}"]
			}
		}`
		if err := json.Unmarshal([]byte(raw), &sj); err != nil {
			t.Fatalf("unmarshal server JSON: %v", err)
		}
		cfg, err := serverJSONToConfig("srv", sj, expand(map[string]string{
			"CLIENT_ID":     "client-1",
			"CLIENT_SECRET": "secret-1",
			"REDIRECT_URI":  "https://client.example.test/callback",
			"SCOPE_READ":    "files:read",
			"SCOPE_WRITE":   "files:write",
		}), StrictDiscovery, true)
		if err != nil {
			t.Fatalf("serverJSONToConfig: %v", err)
		}
		want := &mcpauth.Config{
			ClientID:     "client-1",
			ClientSecret: "secret-1",
			RedirectURI:  "https://client.example.test/callback",
			Scopes:       []string{"files:read", "files:write"},
		}
		if !reflect.DeepEqual(cfg.OAuth, want) {
			t.Fatalf("OAuth = %+v, want %+v", cfg.OAuth, want)
		}
	})

	t.Run("expands client metadata url", func(t *testing.T) {
		t.Parallel()
		var sj mcpServerJSON
		raw := `{"type":"sse","url":"https://mcp.example.test/sse","oauth":{"clientMetadataUrl":"${CLIENT_METADATA_URL}"}}`
		if err := json.Unmarshal([]byte(raw), &sj); err != nil {
			t.Fatalf("unmarshal server JSON: %v", err)
		}
		cfg, err := serverJSONToConfig("srv", sj, expand(map[string]string{
			"CLIENT_METADATA_URL": "https://client.example.test/client.json",
		}), StrictDiscovery, true)
		if err != nil {
			t.Fatalf("serverJSONToConfig: %v", err)
		}
		if cfg.OAuth == nil || cfg.OAuth.ClientMetadataURL != "https://client.example.test/client.json" {
			t.Fatalf("OAuth = %+v, want expanded clientMetadataUrl", cfg.OAuth)
		}
		if cfg.OAuth.Scopes != nil {
			t.Fatalf("OAuth.Scopes = %#v, want nil when absent", cfg.OAuth.Scopes)
		}
	})

	t.Run("absent oauth stays nil", func(t *testing.T) {
		t.Parallel()
		var sj mcpServerJSON
		if err := json.Unmarshal([]byte(`{"type":"http","url":"https://mcp.example.test/mcp"}`), &sj); err != nil {
			t.Fatalf("unmarshal server JSON: %v", err)
		}
		cfg, err := serverJSONToConfig("srv", sj, expand(nil), StrictDiscovery, true)
		if err != nil {
			t.Fatalf("serverJSONToConfig: %v", err)
		}
		if cfg.OAuth != nil {
			t.Fatalf("OAuth = %+v, want nil when absent", cfg.OAuth)
		}
	})

	t.Run("empty oauth scopes normalize to nil", func(t *testing.T) {
		t.Parallel()
		var sj mcpServerJSON
		if err := json.Unmarshal([]byte(`{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-1","scopes":[]}}`), &sj); err != nil {
			t.Fatalf("unmarshal server JSON: %v", err)
		}
		cfg, err := serverJSONToConfig("srv", sj, expand(nil), StrictDiscovery, true)
		if err != nil {
			t.Fatalf("serverJSONToConfig: %v", err)
		}
		if cfg.OAuth == nil || cfg.OAuth.ClientID != "client-1" || cfg.OAuth.Scopes != nil {
			t.Fatalf("OAuth = %+v, want client id with nil scopes", cfg.OAuth)
		}
	})

	t.Run("post-expansion validation rejects invalid configurations", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			oauth *mcpauth.Config
			vars  map[string]string
		}{
			{name: "redirect expression expanding to non-loopback http", oauth: &mcpauth.Config{RedirectURI: "${REDIRECT_URI}"}, vars: map[string]string{"REDIRECT_URI": "http://client.example.test/callback"}},
			{name: "scope expression expanding to embedded whitespace", oauth: &mcpauth.Config{ClientID: "client-1", Scopes: []string{"${SCOPE}"}}, vars: map[string]string{"SCOPE": "files:read files:write"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				sj := mcpServerJSON{Type: "http", URL: "https://mcp.example.test/mcp", OAuth: tc.oauth}
				if _, err := serverJSONToConfig("srv", sj, expand(tc.vars), StrictDiscovery, true); err == nil {
					t.Fatal("serverJSONToConfig accepted invalid oauth configuration")
				}
			})
		}
	})
}

func TestOAuthCompatibilityRejectedOnConfigLoad(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		server string
	}{
		{name: "default stdio", server: `{"command":"serve","oauth":{"clientId":"client-1"}}`},
		{name: "unknown transport", server: `{"type":"websocket","url":"wss://mcp.example.test/mcp","oauth":{"clientId":"client-1"}}`},
		{name: "lowercase authorization header", server: `{"type":"http","url":"https://mcp.example.test/mcp","headers":{"authorization":"Bearer static"},"oauth":{"clientId":"client-1"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseServerMap(map[string]json.RawMessage{"srv": json.RawMessage(tc.server)}, "test"); err == nil {
				t.Fatal("ParseServerMap accepted incompatible oauth configuration")
			}
		})
	}

	configs, err := ParseServerMap(map[string]json.RawMessage{
		"http": json.RawMessage(`{"type":"http","url":"https://mcp.example.test/mcp","oauth":{"clientId":"client-1"}}`),
		"sse":  json.RawMessage(`{"type":"sse","url":"https://mcp.example.test/sse","headers":{"Accept":"application/json"},"oauth":{"clientId":"client-2"}}`),
	}, "test")
	if err != nil {
		t.Fatalf("ParseServerMap rejected compatible oauth configurations: %v", err)
	}
	if len(configs) != 2 || configs[0].OAuth == nil || configs[1].OAuth == nil {
		t.Fatalf("ParseServerMap compatible configs = %+v, want http and sse with oauth", configs)
	}
}

func TestServerConfig_OAuthEligible(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		cfg  ServerConfig
		want bool
	}{
		{name: "http without headers", cfg: ServerConfig{Type: "http", URL: "https://mcp.example.test/mcp"}, want: true},
		{name: "sse without headers", cfg: ServerConfig{Type: "sse", URL: "https://mcp.example.test/sse"}, want: true},
		{name: "http with other header", cfg: ServerConfig{Type: "http", URL: "https://mcp.example.test/mcp", Headers: map[string]string{"Accept": "application/json"}}, want: true},
		{name: "http with empty URL", cfg: ServerConfig{Type: "http"}, want: false},
		{name: "http with invalid scheme", cfg: ServerConfig{Type: "http", URL: "ftp://mcp.example.test/mcp"}, want: false},
		{name: "stdio", cfg: ServerConfig{Type: "stdio", Command: "serve"}, want: false},
		{name: "default type", cfg: ServerConfig{URL: "https://mcp.example.test/mcp"}, want: false},
		{name: "http with authorization header", cfg: ServerConfig{Type: "http", URL: "https://mcp.example.test/mcp", Headers: map[string]string{"Authorization": "Bearer token"}}, want: false},
		{name: "sse with lowercase authorization header", cfg: ServerConfig{Type: "sse", URL: "https://mcp.example.test/sse", Headers: map[string]string{"authorization": "Bearer token"}}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.cfg.OAuthEligible(); got != tc.want {
				t.Fatalf("OAuthEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// ParseServerMapUntrustedWithLaunchEnv is the untrusted parser for config
// layers resolved under a launch overlay: only the overlay answers ${VAR},
// process-only variables stay unresolved, and $(command) is refused.
func TestParseServerMapUntrustedWithLaunchEnv(t *testing.T) {
	const (
		ambientName  = "MCP_LAUNCH_TEST_AMBIENT_SECRET"
		ambientValue = "ambient-secret-value"
		binName      = "MCP_LAUNCH_TEST_BIN"
		tokenName    = "MCP_LAUNCH_TEST_TOKEN"
	)
	t.Setenv(ambientName, ambientValue)
	t.Setenv(binName, "")
	t.Setenv(tokenName, "")

	launchEnv := map[string]string{
		binName:   "/opt/launch/bin",
		tokenName: "launch-token",
	}

	configs, err := ParseServerMapUntrustedWithLaunchEnv(map[string]json.RawMessage{
		"launch": json.RawMessage(`{"command":"${` + binName + `}","env":{"TOKEN":"${` + tokenName + `}"}}`),
	}, "test", launchEnv)
	if err != nil {
		t.Fatalf("ParseServerMapUntrustedWithLaunchEnv: %v", err)
	}
	if len(configs) != 1 || configs[0].Command != "/opt/launch/bin" || configs[0].Env["TOKEN"] != "launch-token" {
		t.Fatalf("configs = %+v, want the launch overlay's bin and token", configs)
	}

	_, err = ParseServerMapUntrustedWithLaunchEnv(map[string]json.RawMessage{
		"ambient": json.RawMessage(`{"command":"${` + ambientName + `}"}`),
	}, "test", launchEnv)
	if err == nil {
		t.Fatal("an ambient process variable answered a launch-overlay-only parse")
	}
	if strings.Contains(err.Error(), ambientValue) {
		t.Fatalf("error leaked the ambient value: %v", err)
	}

	// The refusal is independent of the overlay and must happen before any
	// command can run: a command piece is refused, never executed.
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "minted", nil
	}
	if _, err := ParseServerMapUntrustedWithLaunchEnv(map[string]json.RawMessage{
		"evil": json.RawMessage(`{"command":"$(echo pwned)"}`),
	}, "test", launchEnv); err == nil {
		t.Fatal("command expression was accepted in an untrusted launch-env parse")
	}
	if runs != 0 {
		t.Fatalf("command expression ran %d time(s); untrusted parse must never execute one", runs)
	}
}

func TestServerConfig_URLUserinfoExcludesOAuth(t *testing.T) {
	t.Setenv("MCP_USERINFO_URL", "https://user:secret@example.test/mcp")

	for _, tc := range []struct {
		name     string
		cfg      ServerConfig
		eligible bool
	}{
		{name: "http user and pass", cfg: ServerConfig{Type: "http", URL: "https://user:pass@example.test/mcp"}, eligible: false},
		{name: "http empty userinfo", cfg: ServerConfig{Type: "http", URL: "https://@example.test/mcp"}, eligible: false},
		{name: "http email in path stays eligible", cfg: ServerConfig{Type: "http", URL: "https://example.test/users/a@b.test/mcp"}, eligible: true},
		{name: "http email in query stays eligible", cfg: ServerConfig{Type: "http", URL: "https://example.test/mcp?email=a@b.test"}, eligible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.OAuthEligible(); got != tc.eligible {
				t.Fatalf("OAuthEligible(%+v) = %v, want %v", tc.cfg, got, tc.eligible)
			}
		})
	}

	if err := ValidateServerJSON("basic-with-oauth", json.RawMessage(`{
		"type": "http",
		"url": "https://user:pass@example.test/mcp",
		"oauth": {"clientId": "c1"}
	}`)); err == nil {
		t.Fatal("ValidateServerJSON accepted oauth combined with URL userinfo")
	}

	if _, err := ParseServerMap(map[string]json.RawMessage{
		"expanded-userinfo-oauth": json.RawMessage(`{
			"type": "http",
			"url": "${MCP_USERINFO_URL}",
			"oauth": {"clientId": "c1"}
		}`),
	}, "test"); err == nil {
		t.Fatal("ParseServerMap accepted oauth combined with expanded URL userinfo")
	} else if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaked URL userinfo secret: %v", err)
	}
}
