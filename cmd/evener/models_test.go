package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/llm/registry"
)

func modelsTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("EVENER_PROVIDERS_CONFIG", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("EVENER_OFFLINE", "1")
	// No provider credential or endpoint variable of the developer's shell may
	// reach a fixture: a configured instance would make list/inspect dial it.
	for _, v := range curatedProviderEnvVars(t) {
		t.Setenv(v, "")
		os.Unsetenv(v)
	}
}

// modelsFixture points every `evener models` load at the 40-provider
// registry fixture, so the CLI tests are cheap and independent of whatever
// catalog is embedded. It goes in as the runtime catalog cache under the
// test's own state root, which is the same file a real `evener models
// refresh` writes and the same path Load prefers over the embedded snapshot
// (spec §6.4) — no seam in the CLI for a test to reach through.
func modelsFixture(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "llm", "registry", "testdata", "models.dev.sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(mustStateRoot(t), "catalog")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models.dev.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	// The cache replaces the embedded snapshot only when it is newer, so the
	// meta has to be dated after whatever ships in this build.
	meta := fmt.Sprintf("{\"fetched_at\":%q,\"etag\":\"fixture\",\"source\":\"testdata/models.dev.sample.json\"}\n",
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, "models.dev.meta.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestModelsInspect(t *testing.T) {
	modelsTestEnv(t)
	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"inspect", "openai/gpt-5.5"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("inspect: %v (%s)", err, stderr.String())
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("inspect must print JSON: %v\n%s", err, stdout.String())
	}
	if out["protocol"] != "openai-responses" || out["wire_id"] != "gpt-5.5" || out["credential_source"] != "none" {
		t.Fatalf("inspect output: %v", out)
	}
	caps := out["caps"].(map[string]any)
	if caps["max_input_tokens"] != float64(922000) {
		t.Fatalf("inspect caps.max_input_tokens = %v, want 922000", caps["max_input_tokens"])
	}
	req := out["request"].(map[string]any)
	if req["url"] != "https://api.openai.com/v1/responses" || req["auth"] != "bearer" {
		t.Fatalf("request skeleton: %v", req)
	}
	if _, ok := out["provenance"]; !ok {
		t.Fatal("inspect must include provenance")
	}
	if len(anyStrings(out["warnings"])) == 0 {
		t.Fatalf("credential-less inspect must warn: %v", out["warnings"])
	}
}

func anyStrings(v any) []string {
	var out []string
	if list, ok := v.([]any); ok {
		for _, x := range list {
			out = append(out, x.(string))
		}
	}
	return out
}

func TestModelsList(t *testing.T) {
	modelsTestEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk")
	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"list"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(stdout.String(), "anthropic/claude-opus-5") || strings.Contains(stdout.String(), "openai/gpt-5.5") {
		t.Fatalf("list shows instances only by default:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := runModels([]string{"list", "--provider", "groq", "--all"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list --provider: %v", err)
	}
	if !strings.Contains(stdout.String(), "groq/openai/gpt-oss-120b") || !strings.Contains(stdout.String(), "openai-chat") {
		t.Fatalf("list --provider groq:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := runModels([]string{"list", "--provider", "cohere", "--all"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if listedRow(stdout.String(), "cohere/") == "" {
		t.Fatalf("--all must list the hidden provider as a bare row:\n%s", stdout.String())
	}
}

func TestModelsListAllCoversCuratedProviders(t *testing.T) {
	modelsTestEnv(t)
	modelsFixture(t)
	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"list", "--all"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list --all: %v (%s)", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "huggingface/") {
		t.Fatal("--all must list a curated provider that is not an instance")
	}
	if listedRow(out, "cohere/") == "" {
		t.Fatalf("--all must list a hidden provider as a bare row:\n%s", out)
	}
	stdout.Reset()
	if err := runModels([]string{"list", "--provider", "huggingface"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list --provider huggingface: %v (%s)", err, stderr.String())
	}
	out = stdout.String()
	r, _, err := loadCLIRegistry()
	if err != nil {
		t.Fatal(err)
	}
	ids, err := r.CatalogModelIDs("huggingface")
	if err != nil || len(ids) == 0 {
		t.Fatalf("huggingface catalog ids = %v, %v", ids, err)
	}
	res, err := r.ResolveCatalog("huggingface", ids[0])
	if err != nil || len(res.Warnings) == 0 {
		t.Fatalf("a curated id that is not an instance resolves with warnings: %v %v", res.Warnings, err)
	}
	if row := listedRow(out, "huggingface/"+ids[0]); !strings.Contains(row, strings.Join(res.Warnings, "; ")) {
		t.Fatalf("a curated id lists with its resolution's warnings %q:\n%s", res.Warnings, out)
	}
	stdout.Reset()
	if err := runModels([]string{"list", "--provider", "nope"}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatal("an unknown provider must error")
	}
}

func TestModelsListExplicitInstanceKeepsItsOwnHiddenFlag(t *testing.T) {
	modelsTestEnv(t)
	modelsFixture(t)
	t.Setenv("AZURE_RESOURCE_NAME", "")
	os.Unsetenv("AZURE_RESOURCE_NAME")
	cfg := "[providers.azure]\n[providers.azure.vars]\n\"AZURE_RESOURCE_NAME\" = \"contoso-prod\"\n"
	setModelsProvidersConfig(t, cfg)
	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"list", "--provider", "azure"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list --provider azure: %v (%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "azure/gpt-5.5") {
		t.Fatalf("an instance whose own vars resolve its base URL is not hidden:\n%s", stdout.String())
	}
}

func TestModelsInspectMasksLiteralAuthHeaders(t *testing.T) {
	modelsTestEnv(t)
	modelsFixture(t)
	cfg := "[providers.gw]\nbase = \"openai\"\nbase_url = \"" + gatewayModelsServer(t, 0) + "\"\nheaders = { \"Authorization\" = \"Bearer literal\", \"x-api-key\" = \"literal2\" }\n"
	setModelsProvidersConfig(t, cfg)
	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"inspect", "gw/gpt-5.5"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("inspect: %v (%s)", err, stderr.String())
	}
	if strings.Contains(stdout.String(), "literal") {
		t.Fatalf("a literal credential header must be masked:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), `"***"`) {
		t.Fatalf("inspect must show the masked header:\n%s", stdout.String())
	}
}

func setModelsProvidersConfig(t *testing.T, cfg string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "providers.toml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", path)
	return path
}

// Flag day (spec §14.1): an old-schema providers.toml is not downgraded to a
// note any more. The command exits with the pointer at the section that says
// what to do about the file.
func TestModelsOldSchemaIsTheFlagDayError(t *testing.T) {
	modelsTestEnv(t)
	path := setModelsProvidersConfig(t, "[instances.openai]\ntype = \"openai\"\n")
	var stdout, stderr bytes.Buffer
	err := runModels([]string{"inspect", "anthropic/claude-opus-5"}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatalf("an old-schema providers.toml must fail the command; stdout:\n%s", stdout.String())
	}
	if !errors.Is(err, registry.ErrOldSchema) {
		t.Fatalf("error must be the §14.1 flag-day error: %v", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("error must name the file: %v", err)
	}
}

// TestModelsListOldSchemaIsTheFlagDayError is
// TestModelsOldSchemaIsTheFlagDayError's sibling for the `list` subcommand:
// `evener models list` shares loadCLIRegistryWithNotices with `inspect`, so an
// old-schema providers.toml must fail it the same way (spec §14.1).
func TestModelsListOldSchemaIsTheFlagDayError(t *testing.T) {
	modelsTestEnv(t)
	path := setModelsProvidersConfig(t, "[instances.openai]\ntype = \"openai\"\n")
	var stdout, stderr bytes.Buffer
	err := runModels([]string{"list"}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatalf("an old-schema providers.toml must fail the command; stdout:\n%s", stdout.String())
	}
	if !errors.Is(err, registry.ErrOldSchema) {
		t.Fatalf("error must be the §14.1 flag-day error: %v", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("error must name the file: %v", err)
	}
}

func TestModelsRefreshUsesInjectedFetcher(t *testing.T) {
	modelsTestEnv(t)
	raw, _, err := registry.EmbeddedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	old := modelsRefreshFetcher
	t.Cleanup(func() { modelsRefreshFetcher = old })
	modelsRefreshFetcher = func(_ context.Context, _ string) ([]byte, string, bool, error) {
		calls++
		return raw, `W/"test"`, false, nil
	}
	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"refresh", "--force"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if calls != 1 || !strings.Contains(stdout.String(), `W/"test"`) {
		t.Fatalf("refresh output: %q calls=%d", stdout.String(), calls)
	}
	stdout.Reset()
	if err := runModels([]string{"refresh"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || stdout.Len() == 0 {
		t.Fatalf("a fresh cache is skipped without --force: %q", stdout.String())
	}
}

func TestModelsUsageAndUnknown(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := runModels(nil, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("usage: %v", err)
	}
	requireOnlyStderr(t, &stdout, &stderr)
	err := runModels([]string{"bogus"}, strings.NewReader(""), &stdout, &stderr)
	if unknown, ok := errors.AsType[*unknownSubcommandError](err); !ok || unknown.name != "bogus" {
		t.Fatalf("unknown subcommand error = %v, want an unknownSubcommandError naming bogus", err)
	}
}

// listedRow returns the `evener models list` row whose REF is ref, or "" when
// none is listed.
func listedRow(out, ref string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == ref {
			return line
		}
	}
	return ""
}

// The read-only models commands need no state home: with neither XDG_STATE_HOME
// nor HOME they list from the embedded catalog, while refresh (which writes the
// catalog cache) reports the missing state root.
func TestModelsReadOnlyCommandsNeedNoStateHome(t *testing.T) {
	modelsTestEnv(t)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home

	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"list", "--all"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list --all: %v (%s)", err, stderr.String())
	}
	if stdout.Len() == 0 {
		t.Fatal("list --all printed nothing")
	}
	if err := runModelsRefresh(nil, &stdout, &stderr); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("refresh error = %v, want ErrNoStateHome", err)
	}
}

func TestModelsCompactionThreshold(t *testing.T) {
	modelsTestEnv(t)
	modelsFixture(t)
	cfg := "[providers.anthropic]\n[providers.anthropic.models.\"claude-opus-5\"]\ncompaction_threshold = 250000\n"
	setModelsProvidersConfig(t, cfg)

	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"list", "--provider", "anthropic"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list --provider anthropic: %v (%s)", err, stderr.String())
	}
	row := listedRow(stdout.String(), "anthropic/claude-opus-5")
	if !strings.Contains(row, "compact=250000; ") {
		t.Fatalf("expected NOTES column to prepend compact=250000 before warnings, got row:\n%s", row)
	}

	stdout.Reset()
	stderr.Reset()
	if err := runModels([]string{"inspect", "anthropic/claude-opus-5"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("inspect anthropic/claude-opus-5: %v (%s)", err, stderr.String())
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("inspect JSON unmarshal: %v\n%s", err, stdout.String())
	}
	caps, _ := out["caps"].(map[string]any)
	if caps["compaction_threshold"] != float64(250000) {
		t.Fatalf("inspect caps.compaction_threshold = %v, want 250000", caps["compaction_threshold"])
	}
	prov, _ := out["provenance"].(map[string]any)
	if prov["CompactionThreshold"] != "config/row" {
		t.Fatalf("inspect provenance.CompactionThreshold = %v, want config/row", prov["CompactionThreshold"])
	}
}

func TestModelsListDisabled(t *testing.T) {
	modelsTestEnv(t)
	modelsFixture(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk")
	t.Setenv("ANTHROPIC_BASE_URL", gatewayModelsServer(t, 0))
	cfg := "[providers.anthropic]\napi_key = \"sk\"\n[providers.anthropic.models.\"claude-opus-4-6\"]\ndisabled = true\n"
	setModelsProvidersConfig(t, cfg)
	const ref = "anthropic/claude-opus-4-6"
	var stdout, stderr bytes.Buffer
	if err := runModels([]string{"list", "--provider", "anthropic"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list: %v (%s)", err, stderr.String())
	}
	if listedRow(stdout.String(), ref) != "" {
		t.Fatalf("a disabled model must not list by default:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := runModels([]string{"list", "--provider", "anthropic", "--all"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("list --all: %v (%s)", err, stderr.String())
	}
	if fields := strings.Fields(listedRow(stdout.String(), ref)); len(fields) != 2 || fields[1] != "disabled" {
		t.Fatalf("--all must show the disabled row flagged:\n%s", stdout.String())
	}
}
