package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/internal/plugins"
)

// recordingPluginManager is the plugin store boundary for tests that watch
// what the plugin commands ask of it: every call is recorded with the
// arguments the command derived, and each call answers err.
type recordingPluginManager struct {
	err     error
	seedErr error
	updated []plugins.UpgradedPlugin
	// entry answers Install and Upgrade, entries answers UpdateAll, removed
	// answers Gc and location answers a marketplace add.
	entry    plugins.InstallEntry
	entries  []plugins.InstallEntry
	removed  []string
	location string
	calls    []string
}

func (m *recordingPluginManager) record(format string, args ...any) error {
	m.calls = append(m.calls, fmt.Sprintf(format, args...))
	return m.err
}

func (m *recordingPluginManager) SeedDefaultMarketplaces(context.Context) (bool, error) {
	return false, m.seedErr
}

func (m *recordingPluginManager) ListMarketplaces(context.Context) (plugins.Marketplaces, error) {
	return nil, m.record("ListMarketplaces")
}

func (m *recordingPluginManager) AddMarketplace(_ context.Context, _ string, src plugins.Source) (plugins.MarketplaceRef, error) {
	return plugins.MarketplaceRef{InstallLocation: m.location}, m.record("AddMarketplace %s %s%s", src.Kind, src.Repo, src.URL)
}

func (m *recordingPluginManager) ReplaceMarketplace(_ context.Context, _ string, src plugins.Source) (plugins.MarketplaceRef, error) {
	return plugins.MarketplaceRef{InstallLocation: m.location}, m.record("ReplaceMarketplace %s %s%s", src.Kind, src.Repo, src.URL)
}

func (m *recordingPluginManager) RemoveMarketplace(_ context.Context, name string) error {
	return m.record("RemoveMarketplace %s", name)
}

func (m *recordingPluginManager) RefreshMarketplace(_ context.Context, name string) error {
	return m.record("RefreshMarketplace %s", name)
}

func (m *recordingPluginManager) Browse(_ context.Context, name string) (plugins.Catalog, error) {
	return plugins.Catalog{Name: name}, m.record("Browse %s", name)
}

func (m *recordingPluginManager) List(context.Context) ([]plugins.ListItem, error) {
	return nil, m.record("List")
}

func (m *recordingPluginManager) Install(_ context.Context, plugin, marketplace string) (plugins.InstallEntry, error) {
	return m.entry, m.record("Install %s %s", plugin, marketplace)
}

func (m *recordingPluginManager) Remove(_ context.Context, plugin, marketplace string) error {
	return m.record("Remove %s %s", plugin, marketplace)
}

func (m *recordingPluginManager) SetEnabled(_ context.Context, plugin, marketplace string, enabled bool) error {
	return m.record("SetEnabled %s %s %t", plugin, marketplace, enabled)
}

func (m *recordingPluginManager) UpdateAll(context.Context) ([]plugins.InstallEntry, error) {
	return m.entries, m.record("UpdateAll")
}

func (m *recordingPluginManager) Upgrade(_ context.Context, plugin, marketplace string) (plugins.InstallEntry, error) {
	return m.entry, m.record("Upgrade %s %s", plugin, marketplace)
}

func (m *recordingPluginManager) SetAutoUpgrade(_ context.Context, plugin, marketplace string, on bool) error {
	return m.record("SetAutoUpgrade %s %s %t", plugin, marketplace, on)
}

func (m *recordingPluginManager) Gc(context.Context) ([]string, error) {
	return m.removed, m.record("Gc")
}

func (m *recordingPluginManager) Doctor() ([]plugins.DoctorFinding, error) {
	return nil, m.record("Doctor")
}

func (m *recordingPluginManager) UpdateAutoUpgrade(context.Context) ([]plugins.UpgradedPlugin, error) {
	return m.updated, m.record("UpdateAutoUpgrade")
}

// drivePlugin runs `evener plugin args...` against m with a private config
// root, returning the command's error and streams.
func drivePlugin(t *testing.T, m *recordingPluginManager, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	swapPluginManager(t, m)
	var out, errb bytes.Buffer
	err = runPlugin(args, nil, &out, &errb)
	return out.String(), errb.String(), err
}

// The verbs that reach the plugin store, each in its smallest successful form.
var pluginStoreCommands = []struct {
	name string
	args []string
	// call is what the command asks of the store.
	call string
}{
	{"marketplace list", []string{"marketplace", "list"}, "ListMarketplaces"},
	{"marketplace add github", []string{"marketplace", "add", "--yes", "acme/plugins"}, "AddMarketplace github acme/plugins"},
	{"marketplace add url", []string{"marketplace", "add", "--yes", "https://example.com/p.git"}, "AddMarketplace url https://example.com/p.git"},
	{"marketplace add replace", []string{"marketplace", "add", "--replace", "--yes", "acme/plugins"}, "ReplaceMarketplace github acme/plugins"},
	{"marketplace remove", []string{"marketplace", "remove", "acme"}, "RemoveMarketplace acme"},
	{"marketplace refresh", []string{"marketplace", "refresh", "acme"}, "RefreshMarketplace acme"},
	{"marketplace browse", []string{"marketplace", "browse", "acme"}, "Browse acme"},
	{"list", []string{"list"}, "List"},
	{"install", []string{"install", "--yes", "widget@acme"}, "Install widget acme"},
	{"remove", []string{"remove", "widget@acme"}, "Remove widget acme"},
	{"enable", []string{"enable", "widget@acme"}, "SetEnabled widget acme true"},
	{"disable", []string{"disable", "widget@acme"}, "SetEnabled widget acme false"},
	{"upgrade all", []string{"upgrade", "--all"}, "UpdateAll"},
	{"upgrade one", []string{"upgrade", "widget@acme"}, "Upgrade widget acme"},
	{"auto-upgrade on", []string{"auto-upgrade", "widget@acme"}, "SetAutoUpgrade widget acme true"},
	{"auto-upgrade off", []string{"auto-upgrade", "--off", "widget@acme"}, "SetAutoUpgrade widget acme false"},
	{"gc", []string{"gc"}, "Gc"},
	{"doctor", []string{"doctor"}, "Doctor"},
}

func TestPluginCommandsAskTheStoreForWhatTheyWereGiven(t *testing.T) {
	for _, tc := range pluginStoreCommands {
		t.Run(tc.name, func(t *testing.T) {
			m := &recordingPluginManager{}
			if _, stderr, err := drivePlugin(t, m, tc.args...); err != nil {
				t.Fatalf("runPlugin(%v): %v\n%s", tc.args, err, stderr)
			}
			if !slices.Equal(m.calls, []string{tc.call}) {
				t.Fatalf("store calls = %q, want %q", m.calls, []string{tc.call})
			}
		})
	}
}

// A store failure comes back as the command's error, with the store's own
// error identity and no success output.
func TestPluginCommandsReturnTheStoresFailure(t *testing.T) {
	for _, tc := range pluginStoreCommands {
		t.Run(tc.name, func(t *testing.T) {
			errStore := errors.New("store failed")
			m := &recordingPluginManager{err: errStore}
			stdout, _, err := drivePlugin(t, m, tc.args...)
			if !errors.Is(err, errStore) {
				t.Fatalf("runPlugin(%v) error = %v, want the store's failure", tc.args, err)
			}
			if stdout != "" {
				t.Fatalf("runPlugin(%v) printed %q although the store failed", tc.args, stdout)
			}
			if !slices.Equal(m.calls, []string{tc.call}) {
				t.Fatalf("store calls = %q, want only %q", m.calls, []string{tc.call})
			}
		})
	}
}

// Input the command cannot use never reaches the store: an unknown flag, a
// missing operand, and a plugin reference without its marketplace.
func TestPluginCommandsRejectMalformedInputBeforeTheStore(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"marketplace without a verb", []string{"marketplace"}},
		{"marketplace unknown verb", []string{"marketplace", "wat"}},
		{"marketplace list flag", []string{"marketplace", "list", "--bad"}},
		{"marketplace add flag", []string{"marketplace", "add", "--bad"}},
		{"marketplace add without a source", []string{"marketplace", "add", "--yes"}},
		{"marketplace remove flag", []string{"marketplace", "remove", "--bad"}},
		{"marketplace remove without a name", []string{"marketplace", "remove"}},
		{"marketplace refresh flag", []string{"marketplace", "refresh", "--bad"}},
		{"marketplace refresh without a name", []string{"marketplace", "refresh"}},
		{"marketplace browse flag", []string{"marketplace", "browse", "--bad"}},
		{"marketplace browse without a name", []string{"marketplace", "browse"}},
		{"list flag", []string{"list", "--bad"}},
		{"install flag", []string{"install", "--bad"}},
		{"install without a plugin", []string{"install", "--yes"}},
		{"install without a marketplace", []string{"install", "--yes", "widget"}},
		{"remove flag", []string{"remove", "--bad"}},
		{"remove without a marketplace", []string{"remove", "widget"}},
		{"enable flag", []string{"enable", "--bad"}},
		{"enable without a marketplace", []string{"enable", "widget"}},
		{"disable flag", []string{"disable", "--bad"}},
		{"disable without a marketplace", []string{"disable", "widget"}},
		{"upgrade flag", []string{"upgrade", "--bad"}},
		{"upgrade without a plugin", []string{"upgrade"}},
		{"upgrade without a marketplace", []string{"upgrade", "widget"}},
		{"auto-upgrade flag", []string{"auto-upgrade", "--bad"}},
		{"auto-upgrade without a marketplace", []string{"auto-upgrade", "widget"}},
		{"gc flag", []string{"gc", "--bad"}},
		{"doctor flag", []string{"doctor", "--bad"}},
		{"check-now flag", []string{"check-now", "--bad"}},
		{"unknown verb", []string{"bogus"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &recordingPluginManager{}
			stdout, _, err := drivePlugin(t, m, tc.args...)
			if err == nil {
				t.Fatalf("runPlugin(%v) succeeded", tc.args)
			}
			if stdout != "" {
				t.Errorf("runPlugin(%v) printed %q for input it rejected", tc.args, stdout)
			}
			if len(m.calls) != 0 {
				t.Errorf("runPlugin(%v) reached the store: %q", tc.args, m.calls)
			}
		})
	}
}

// Seeding the default marketplaces is best effort: its failure is a warning
// and the command the user asked for still runs.
func TestPluginCommandRunsWhenSeedingTheDefaultMarketplacesFails(t *testing.T) {
	m := &recordingPluginManager{seedErr: errors.New("seed failed")}
	_, stderr, err := drivePlugin(t, m, "gc")
	if err != nil {
		t.Fatalf("gc after a seeding failure: %v", err)
	}
	if !slices.Equal(m.calls, []string{"Gc"}) {
		t.Fatalf("store calls = %q, want the requested gc", m.calls)
	}
	if stderr == "" {
		t.Fatal("the seeding failure was not reported")
	}
}

// check-now reports what it upgraded and what failed together, and a failed
// pass is not a failed command.
func TestPluginCheckNowReportsUpgradesAndFailureTogether(t *testing.T) {
	upgraded := []plugins.UpgradedPlugin{{Plugin: "widget", Marketplace: "acme", Entry: plugins.InstallEntry{Version: "2"}}}
	errPass := errors.New("one plugin failed")

	t.Run("json", func(t *testing.T) {
		m := &recordingPluginManager{updated: upgraded, err: errPass}
		stdout, _, err := drivePlugin(t, m, "check-now", "--json")
		if err != nil {
			t.Fatalf("check-now --json: %v", err)
		}
		var got checkNowResult
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("check-now --json wrote %q: %v", stdout, err)
		}
		if !slices.Equal(got.Updated, []string{"widget@acme"}) || got.Error == "" {
			t.Fatalf("result = %+v, want the upgraded ref and the pass's error", got)
		}
	})

	t.Run("json without a failure", func(t *testing.T) {
		m := &recordingPluginManager{updated: upgraded}
		stdout, _, _ := drivePlugin(t, m, "check-now", "--json")
		var got checkNowResult
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("check-now --json wrote %q: %v", stdout, err)
		}
		if !slices.Equal(got.Updated, []string{"widget@acme"}) || got.Error != "" {
			t.Fatalf("result = %+v, want the upgraded ref and no error", got)
		}
	})

	t.Run("text", func(t *testing.T) {
		m := &recordingPluginManager{updated: upgraded, err: errPass}
		stdout, stderr, err := drivePlugin(t, m, "check-now")
		if err != nil {
			t.Fatalf("check-now: %v", err)
		}
		if !strings.Contains(stdout, "widget@acme") {
			t.Errorf("stdout = %q, want the upgraded plugin named", stdout)
		}
		if stderr == "" {
			t.Error("the failed pass was not reported on stderr")
		}
	})
}

type closedPipeWriter struct{}

func (closedPipeWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// A reader that closed stdout early gets the write failure as the command's
// error when the output is JSON.
func TestPluginJSONRenderersReturnWriteFailures(t *testing.T) {
	checks := map[string]error{
		"catalog":      renderCatalog(closedPipeWriter{}, plugins.Catalog{}, true),
		"marketplaces": renderMarketplaces(closedPipeWriter{}, nil, true),
		"plugin list":  renderPluginList(closedPipeWriter{}, nil, true),
	}
	for name, err := range checks {
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%s: error = %v, want the write failure", name, err)
		}
	}
}

// Each yes/no column of the plugin table follows its own flag: setting one
// field changes that column and no other.
func TestPluginListTableColumnsFollowTheirFlags(t *testing.T) {
	row := func(item plugins.ListItem) []string {
		var out bytes.Buffer
		if err := renderPluginList(&out, []plugins.ListItem{item}, false); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("table = %q, want a header and one row", out.String())
		}
		return strings.Fields(lines[1])
	}
	base := plugins.ListItem{Plugin: "widget", Marketplace: "acme", Version: "1"}
	plain := row(base)
	if len(plain) != 5 {
		t.Fatalf("row = %v, want plugin ref, version and three flag columns", plain)
	}
	for _, tc := range []struct {
		name   string
		edit   func(*plugins.ListItem)
		column int
	}{
		{"enabled", func(i *plugins.ListItem) { i.Enabled = true }, 2},
		{"auto-upgrade", func(i *plugins.ListItem) { i.AutoUpgrade = true }, 3},
		{"broken", func(i *plugins.ListItem) { i.Broken = true }, 4},
	} {
		item := base
		tc.edit(&item)
		got := row(item)
		for i := range plain {
			if changed := got[i] != plain[i]; changed != (i == tc.column) {
				t.Errorf("%s: column %d changed = %v (row %v vs %v)", tc.name, i, changed, got, plain)
			}
		}
	}
	if plain[0] != "widget@acme" || plain[1] != "1" {
		t.Errorf("row = %v, want the plugin@marketplace reference and the version", plain)
	}
}

// Marketplaces are listed in name order whatever order the registry holds them.
func TestPluginMarketplaceTableIsSortedByName(t *testing.T) {
	mk := plugins.Marketplaces{
		"charlie": {Source: plugins.Source{Kind: plugins.SourceDirectory, Path: "c"}, LastUpdated: time.Unix(0, 0)},
		"alpha":   {Source: plugins.Source{Kind: plugins.SourceGitHub, Repo: "a/a"}, LastUpdated: time.Unix(0, 0)},
		"bravo":   {Source: plugins.Source{Kind: plugins.SourceURL, URL: "u"}, LastUpdated: time.Unix(0, 0)},
	}
	var out bytes.Buffer
	if err := renderMarketplaces(&out, mk, false); err != nil {
		t.Fatal(err)
	}
	var names []string
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		names = append(names, strings.Fields(line)[0])
	}
	if !slices.Equal(names, []string{"alpha", "bravo", "charlie"}) {
		t.Fatalf("marketplace rows = %v, want name order", names)
	}
}

// What a command reports is what the store did: the install location, the
// versions reached and the directories removed come from the store's answer,
// not from the command's own state.
func TestPluginCommandsReportWhatTheStoreDid(t *testing.T) {
	tests := []struct {
		name  string
		store recordingPluginManager
		args  []string
		want  []string
	}{
		{"marketplace add", recordingPluginManager{location: "/store/marketplaces/acme"}, []string{"marketplace", "add", "--yes", "acme/plugins"}, []string{"/store/marketplaces/acme"}},
		{"install", recordingPluginManager{entry: plugins.InstallEntry{Version: "1.2.3", InstallPath: "/store/widget", Note: "restart-required"}}, []string{"install", "--yes", "widget@acme"}, []string{"1.2.3", "/store/widget", "restart-required"}},
		{"upgrade", recordingPluginManager{entry: plugins.InstallEntry{Version: "2.0.1"}}, []string{"upgrade", "widget@acme"}, []string{"widget@acme", "2.0.1"}},
		{"upgrade all", recordingPluginManager{entries: []plugins.InstallEntry{{Version: "3.1.4"}, {Version: "5.9.2"}}}, []string{"upgrade", "--all"}, []string{"3.1.4", "5.9.2"}},
		{"gc", recordingPluginManager{removed: []string{"/store/cache/one", "/store/cache/two"}}, []string{"gc"}, []string{"/store/cache/one", "/store/cache/two"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := drivePlugin(t, &tc.store, tc.args...)
			if err != nil {
				t.Fatalf("runPlugin(%v): %v\n%s", tc.args, err, stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout = %q, want it to report %q", stdout, want)
				}
			}
		})
	}
}
