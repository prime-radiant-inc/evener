//go:build unix

package hub

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpprofile"
)

const optionsFixtureResponse = `"result":{"configOptions":[` +
	`{"type":"select","id":"model","name":"Model","category":"model","currentValue":"default","options":[{"value":"default","name":"Default"},{"value":"opus","name":"Opus"}]},` +
	`{"type":"select","id":"effort","name":"Effort","category":"thought_level","currentValue":"low","options":[{"value":"low","name":"Low"},{"value":"high","name":"High"}]}` +
	`]}`

func TestHarnessOptionsPeer(t *testing.T) {
	if os.Args[len(os.Args)-1] != "harness-options-peer" {
		return
	}
	trace, err := os.Create(os.Getenv("PROBE_TRACE"))
	if err != nil {
		os.Exit(2)
	}
	for scanner := bufio.NewScanner(os.Stdin); scanner.Scan(); {
		var r struct {
			ID     int
			Method string
			Params struct {
				Cwd string
			}
		}
		if json.Unmarshal(scanner.Bytes(), &r) != nil {
			os.Exit(3)
		}
		fmt.Fprintln(trace, r.Method)
		var result string
		switch r.Method {
		case "initialize":
			result = `"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"options":{}}},"authMethods":[]}`
		case "session/options":
			if r.Params.Cwd == "" {
				os.Exit(4)
			}
			if os.Getenv("PROBE_MODE") == "broken" {
				result = `"error":{"code":-32603,"message":"private vendor data"}`
			} else if os.Getenv("PROBE_MODE") == "empty" {
				result = `"result":{"configOptions":[]}`
			} else {
				result = optionsFixtureResponse
			}
		default:
			os.Exit(5)
		}
		fmt.Printf(`{"jsonrpc":"2.0","id":%d,%s}`+"\n", r.ID, result)
	}
	os.Exit(0)
}

func harnessOptionsHost(t *testing.T) (root, trace string) {
	t.Helper()
	dir := acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("[[harness]]\nid='opts'\ncommand=%q\nargs=['-test.run=^TestHarnessOptionsPeer$','--','harness-options-peer']\nenv=['PROBE_MODE','PROBE_TRACE']\n", exe)
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	trace = filepath.Join(dir, "trace")
	t.Setenv("PROBE_TRACE", trace)
	t.Setenv("PROBE_MODE", "ok")
	return root, trace
}

func assertHarnessOptionsFixture(t *testing.T, options []appwire.HarnessConfigOption) {
	t.Helper()
	if len(options) != 2 {
		t.Fatalf("options: %+v", options)
	}
	model := options[0]
	if model.ID != "model" || model.Label != "Model" || model.Category != "model" || model.CurrentValue != "default" ||
		len(model.Values) != 2 || model.Values[1].Value != "opus" || model.Values[1].Label != "Opus" {
		t.Fatalf("model option: %+v", model)
	}
	if options[1].ID != "effort" || options[1].Category != "thought_level" || options[1].CurrentValue != "low" {
		t.Fatalf("effort option: %+v", options[1])
	}
}

func TestHarnessOptionsProbesAndCaches(t *testing.T) {
	root, trace := harnessOptionsHost(t)
	cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir()}
	ctx := t.Context()
	resp, err := hubHarnessOptions(ctx, cfg, appwire.HarnessOptionsParams{Harness: "opts"})
	if err != nil {
		t.Fatal(err)
	}
	assertHarnessOptionsFixture(t, resp.Options)
	// The probed options are pinned to this installation outside harnesses/<id>.
	if _, err := os.Stat(filepath.Join(root, "harness-options", "opts.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "harnesses", "opts")); !os.IsNotExist(err) {
		t.Fatalf("option discovery created managed harness dir: err=%v", err)
	}
	// A second call is served from the cache: even a broken harness process
	// answers from what the last probe recorded.
	t.Setenv("PROBE_MODE", "broken")
	again, err := hubHarnessOptions(ctx, cfg, appwire.HarnessOptionsParams{Harness: "opts"})
	if err != nil {
		t.Fatal(err)
	}
	assertHarnessOptionsFixture(t, again.Options)
	b, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	// The peer saw exactly one initialize/session/options round trip and no
	// session/new: the probe creates no session.
	if methods := strings.Fields(string(b)); !slices.Equal(methods, []string{"initialize", "session/options"}) {
		t.Fatalf("peer methods: %q", methods)
	}
}

func TestHarnessOptionsRefusals(t *testing.T) {
	_, trace := harnessOptionsHost(t)
	cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir()}
	ctx := t.Context()
	for name, params := range map[string]appwire.HarnessOptionsParams{
		"empty":     {Harness: "  "},
		"native":    {Harness: "evener"},
		"local":     {Harness: "local"},
		"unmounted": {Harness: "missing"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := hubHarnessOptions(ctx, cfg, params); err == nil {
				t.Fatal("refused to reject a non-ACP harness")
			}
		})
	}
	// A host sandbox that forbids harness starts refuses the probe without
	// starting the peer.
	if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "launch.toml"), []byte("sandbox='restricted'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := hubHarnessOptions(ctx, cfg, appwire.HarnessOptionsParams{Harness: "opts"}); err == nil {
		t.Fatal("refused to honor the launch sandbox")
	}
	if _, err := os.Stat(trace); !os.IsNotExist(err) {
		t.Fatalf("peer started under a restricted sandbox: %v", err)
	}
}

func TestHarnessDescriptorsCarryCachedOptions(t *testing.T) {
	root, _ := harnessOptionsHost(t)
	profile, err := lookupACPProfile("opts")
	if err != nil {
		t.Fatal(err)
	}
	descriptors := func() appwire.HarnessDescriptor {
		t.Helper()
		list, err := launchHarnessDescriptors()
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range list {
			if d.ID == "opts" {
				return d
			}
		}
		t.Fatalf("profile missing from descriptors: %+v", list)
		return appwire.HarnessDescriptor{}
	}
	// With no recorded options the descriptor offers no selectors.
	if options := descriptors().ConfigOptions; len(options) != 0 {
		t.Fatalf("options before any probe: %+v", options)
	}
	cached := []acpprofile.AdvertisedOption{{
		ID: "model", Name: "Model", Category: "model", CurrentValue: "default",
		Values: []acpprofile.AdvertisedValue{{Value: "default", Name: "Default"}, {Value: "opus", Name: "Opus"}},
	}}
	if err := acpprofile.SaveAdvertisedOptions(root, "opts", profile.Fingerprint(), cached); err != nil {
		t.Fatal(err)
	}
	options := descriptors().ConfigOptions
	if len(options) != 1 || options[0].ID != "model" || options[0].CurrentValue != "default" ||
		len(options[0].Values) != 2 || options[0].Values[1].Value != "opus" {
		t.Fatalf("cached options on descriptor: %+v", options)
	}
	// An installation change invalidates the cache: the descriptor degrades
	// to no selectors rather than serving stale values.
	if err := acpprofile.SaveAdvertisedOptions(root, "opts", "stale-fingerprint", cached); err != nil {
		t.Fatal(err)
	}
	if options := descriptors().ConfigOptions; len(options) != 0 {
		t.Fatalf("stale options on descriptor: %+v", options)
	}
}

func TestHarnessOptionsEmptyResultCachesAndMarshalsAsArray(t *testing.T) {
	_, trace := harnessOptionsHost(t)
	t.Setenv("PROBE_MODE", "empty")
	cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir()}
	ctx := t.Context()

	resp, err := hubHarnessOptions(ctx, cfg, appwire.HarnessOptionsParams{Harness: "opts"})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if string(wire) != `{"options":[]}` {
		t.Fatalf("empty options JSON = %s, want {\"options\":[]}", wire)
	}

	// Second call must hit the cached empty result rather than re-probing.
	t.Setenv("PROBE_MODE", "broken")
	again, err := hubHarnessOptions(ctx, cfg, appwire.HarnessOptionsParams{Harness: "opts"})
	if err != nil {
		t.Fatalf("second call re-probed instead of hitting empty cache: %v", err)
	}
	wireAgain, err := json.Marshal(again)
	if err != nil {
		t.Fatal(err)
	}
	if string(wireAgain) != `{"options":[]}` {
		t.Fatalf("cached empty options JSON = %s, want {\"options\":[]}", wireAgain)
	}
	b, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if methods := strings.Fields(string(b)); !slices.Equal(methods, []string{"initialize", "session/options"}) {
		t.Fatalf("peer methods = %q, want a single probe", methods)
	}
}

func TestHarnessOptionsConcurrentDispatchAdmitsDirectACP(t *testing.T) {
	pool, ok := concurrentForwardedRequest(appwire.MethodEvenerHarnessOptions, json.RawMessage(`{"harness":"claude"}`))
	if !ok || pool != appwire.LocalSourceID {
		t.Fatalf("concurrentForwardedRequest(evener/harness/options) = (%q, %t), want (%q, true)", pool, ok, appwire.LocalSourceID)
	}
	if _, ok := concurrentForwardedRequest(appwire.MethodEvenerHarnessOptions, json.RawMessage(`{"harness":"evener"}`)); ok {
		t.Fatal("native harness must stay inline for deterministic validation")
	}
	if _, ok := concurrentForwardedRequest(appwire.MethodEvenerHarnessOptions, json.RawMessage(`{invalid`)); ok {
		t.Fatal("malformed params must stay inline for deterministic validation")
	}
}
