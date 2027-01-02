package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

func writePreviewFixturePlugin(t *testing.T, dir, name, marker string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"` + name + `","version":"1.2.3","description":"preview only","hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"touch ` + marker + `"}]}]},"mcpServers":{"marker":{"command":"touch","args":["` + marker + `"]}}}`
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, componentDir := range []string{filepath.Join(dir, "commands"), filepath.Join(dir, "agents"), filepath.Join(dir, "skills", "one")} {
		if err := os.MkdirAll(componentDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "commands", "hello.md"), []byte("hello command"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agents", "reviewer.md"), []byte("---\nname: reviewer\ndescription: review\n---\nReview"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skills", "one", "SKILL.md"), []byte("---\nname: one\ndescription: skill\n---\nSkill"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPluginPreviewIsSideEffectFree(t *testing.T) {
	pluginDir := t.TempDir()
	launchRoot := t.TempDir()
	marker := filepath.Join(t.TempDir(), "marker")
	writePreviewFixturePlugin(t, pluginDir, "preview-fixture", marker)
	cwd := t.TempDir()
	ctl := newHubPluginsController(t.TempDir(), launchRoot)
	selected := []string{"preview-fixture"}
	resp, err := ctl.Preview(context.Background(), appwire.PluginPreviewParams{
		CWD: cwd,
		LaunchOverrides: &appwire.LaunchConfigLayer{
			PluginDirs:     []string{pluginDir},
			EnabledPlugins: &selected,
		},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if len(resp.Plugins) != 1 || !resp.Plugins[0].Selected || resp.Plugins[0].SkillCount != 1 || resp.Plugins[0].AgentCount != 1 || resp.Plugins[0].CommandCount != 1 || resp.Plugins[0].HookCount != 1 || resp.Plugins[0].MCPCount != 1 {
		t.Fatalf("Preview plugins = %+v", resp.Plugins)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview executed marker-producing hook: stat=%v", err)
	}
	if _, err := os.Stat(filepath.Join(launchRoot, "projects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preview created session metadata: stat=%v", err)
	}
}

func TestPluginSelectionBeforeSpawn(t *testing.T) {
	pluginDir := t.TempDir()
	writePreviewFixturePlugin(t, pluginDir, "preview-fixture", filepath.Join(t.TempDir(), "marker"))
	launchRoot := t.TempDir()
	pluginRoot := t.TempDir()
	spawner := &recordingSpawner{}
	cfg := hubcore.WebConfig{LaunchConfigRoot: launchRoot, PluginRoot: pluginRoot, Spawner: spawner}
	selected := []string{"preview-fixture"}
	if err := os.RemoveAll(pluginDir); err != nil {
		t.Fatal(err)
	}
	_, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
		CWD:   "/tmp",
		Model: "openai/gpt-5",
		LaunchOverrides: &appwire.LaunchConfigLayer{
			PluginDirs:     []string{pluginDir},
			EnabledPlugins: &selected,
		},
	})
	if !errors.Is(err, plugins.ErrSelectionUnavailable) {
		t.Fatalf("ThreadStart error = %v, want invalid selection", err)
	}
	if got := len(spawner.Spawns()); got != 0 {
		t.Fatalf("spawn calls = %d, want 0", got)
	}
}

func TestThreadStartPreservesExplicitPluginDirsInChildArgs(t *testing.T) {
	launchRoot := t.TempDir()
	pluginRoot := t.TempDir()
	explicitDir := filepath.Join(t.TempDir(), "explicit")
	installedDir := filepath.Join(pluginRoot, "installed-alpha")
	writePreviewFixturePlugin(t, explicitDir, "explicit-local", filepath.Join(t.TempDir(), "explicit-marker"))
	writePreviewFixturePlugin(t, installedDir, "alpha", filepath.Join(t.TempDir(), "installed-marker"))
	registry := plugins.Registry{
		Plugins: map[string][]plugins.InstallEntry{
			"alpha@acme": {{
				InstallPath: installedDir,
				Version:     "1.0.0",
				InstalledAt: time.Unix(1, 0),
				LastUpdated: time.Unix(1, 0),
				Enabled:     true,
				AutoUpgrade: false,
				Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: installedDir},
			}},
		},
	}
	if err := plugins.SaveRegistry(filepath.Join(pluginRoot, "installed_plugins.json"), registry); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	spawner := &recordingSpawner{}
	cfg := hubcore.WebConfig{LaunchConfigRoot: launchRoot, PluginRoot: pluginRoot, Spawner: spawner}
	selected := []string{"alpha"}

	_, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
		CWD:   t.TempDir(),
		Model: "openai/gpt-5",
		LaunchOverrides: &appwire.LaunchConfigLayer{
			PluginDirs:     []string{explicitDir},
			EnabledPlugins: &selected,
		},
	})
	if err != nil {
		t.Fatalf("ThreadStart: %v", err)
	}
	spawns := spawner.Spawns()
	if len(spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(spawns))
	}
	got := spawns[0].Resolved.Effective
	if !reflect.DeepEqual(got.PluginDirs, []string{explicitDir}) {
		t.Fatalf("spawn PluginDirs = %v, want explicit dirs only [%q]", got.PluginDirs, explicitDir)
	}
	if got.EnabledPlugins == nil || !reflect.DeepEqual(*got.EnabledPlugins, []string{"alpha"}) {
		t.Fatalf("spawn EnabledPlugins = %#v, want [alpha]", got.EnabledPlugins)
	}
	args := launchconfig.ToArgs(spawns[0].Resolved)
	if !slicesContainOrderedFlag(args, "--plugin-dir", explicitDir) {
		t.Fatalf("spawn args = %v, want explicit plugin dir %q", args, explicitDir)
	}
	if slicesContainOrderedFlag(args, "--plugin-dir", installedDir) {
		t.Fatalf("spawn args = %v, do not want registry-installed dir %q", args, installedDir)
	}
	if !slices.Contains(args, "--enabled-plugins=alpha") {
		t.Fatalf("spawn args = %v, want enabled plugin selection", args)
	}
}

func TestThreadStartPassesPluginRootToChildWithoutLeakingRegistryDirs(t *testing.T) {
	launchRoot := t.TempDir()
	pluginRoot := t.TempDir()
	explicitDir := filepath.Join(t.TempDir(), "explicit-alpha")
	installedDir := filepath.Join(pluginRoot, "installed-alpha")
	writePreviewFixturePlugin(t, explicitDir, "alpha", filepath.Join(t.TempDir(), "explicit-marker"))
	writePreviewFixturePlugin(t, installedDir, "alpha", filepath.Join(t.TempDir(), "installed-marker"))
	registry := plugins.Registry{
		Plugins: map[string][]plugins.InstallEntry{
			"alpha@acme": {{
				InstallPath: installedDir,
				Version:     "1.0.0",
				InstalledAt: time.Unix(1, 0),
				LastUpdated: time.Unix(1, 0),
				Enabled:     true,
				AutoUpgrade: false,
				Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: installedDir},
			}},
		},
	}
	if err := plugins.SaveRegistry(filepath.Join(pluginRoot, "installed_plugins.json"), registry); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	spawner := &recordingSpawner{}
	cfg := hubcore.WebConfig{LaunchConfigRoot: launchRoot, PluginRoot: pluginRoot, Spawner: spawner}
	selected := []string{"alpha"}

	_, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
		CWD:   t.TempDir(),
		Model: "openai/gpt-5",
		LaunchOverrides: &appwire.LaunchConfigLayer{
			PluginDirs:     []string{explicitDir},
			EnabledPlugins: &selected,
		},
	})
	if err != nil {
		t.Fatalf("ThreadStart: %v", err)
	}
	spawns := spawner.Spawns()
	if len(spawns) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(spawns))
	}
	if spawns[0].PluginRoot != pluginRoot {
		t.Fatalf("spawn PluginRoot = %q, want %q", spawns[0].PluginRoot, pluginRoot)
	}
	if !reflect.DeepEqual(spawns[0].Resolved.Effective.PluginDirs, []string{explicitDir}) {
		t.Fatalf("spawn PluginDirs = %v, want explicit dirs only [%q]", spawns[0].Resolved.Effective.PluginDirs, explicitDir)
	}
	args := buildSpawnArgs(spawns[0])
	if !slicesContainOrderedFlag(args, "--plugin-root", pluginRoot) {
		t.Fatalf("spawn args = %v, want plugin root %q", args, pluginRoot)
	}
	if !slicesContainOrderedFlag(args, "--plugin-dir", explicitDir) {
		t.Fatalf("spawn args = %v, want explicit plugin dir %q", args, explicitDir)
	}
	if slicesContainOrderedFlag(args, "--plugin-dir", installedDir) {
		t.Fatalf("spawn args = %v, do not want registry-installed dir %q", args, installedDir)
	}
}

func slicesContainOrderedFlag(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

// A request the caller has already abandoned is refused whatever it selected.
// thread/start validates plugins and then detaches from the request context to
// finish the spawn, so a resolver error that IS the caller leaving is the one
// error the handler must not walk past: with the default nil selection it was
// dropped, and the hub spawned a session for a client that had gone.
func TestThreadStartRefusesACancelledRequestWithNoPluginSelection(t *testing.T) {
	spawner := &recordingSpawner{}
	cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir(), PluginRoot: t.TempDir(), Spawner: spawner}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := hubThreadStart(ctx, cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
		CWD:   t.TempDir(),
		Model: "openai/gpt-5",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ThreadStart error = %v, want the launch refused for the cancellation", err)
	}
	assertHubLaunchError(t, err)
	if got := len(spawner.Spawns()); got != 0 {
		t.Fatalf("spawn calls = %d, want 0", got)
	}
}

// Admitting the launch is where the handler stops listening to the
// connection: from the detach on, the outcome deliberately does not depend on
// the caller's fate. So the last thing before it is one more look at that
// connection — a request abandoned while its plugins were being validated must
// not become a session nobody is waiting for.
func TestThreadStartRefusesARequestCancelledDuringValidation(t *testing.T) {
	spawner := &recordingSpawner{}
	cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir(), PluginRoot: t.TempDir(), Spawner: spawner}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resolve := hubResolvePlugins
	t.Cleanup(func() { hubResolvePlugins = resolve })
	hubResolvePlugins = func(ctx context.Context, root string, dirs []string, enabled *[]string, mgr *plugins.Manager) (plugins.LaunchPluginResolution, error) {
		resolution, err := resolve(ctx, root, dirs, enabled, mgr)
		// The client goes while the inventory it asked for is being checked.
		cancel()
		return resolution, err
	}

	_, err := hubThreadStart(ctx, cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
		CWD:   t.TempDir(),
		Model: "openai/gpt-5",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ThreadStart error = %v, want the launch refused for the cancellation", err)
	}
	assertHubLaunchError(t, err)
	if got := len(spawner.Spawns()); got != 0 {
		t.Fatalf("spawn calls = %d, want 0", got)
	}
}

// TestParseSourceItemKeyRejectsMalformedKeys pins parseSourceItemKey's
// refusals that do not depend on reading the parent transcript: an empty
// key, a key that ParseItemKey cannot decode, and a header key (position
// {Entry: 0, ...}), which names no turn.
func TestParseSourceItemKeyRejectsMalformedKeys(t *testing.T) {
	for _, raw := range []string{
		"",
		"   ",
		"turn_3", // the retired sourceTurnId spelling, not an item key
		"not-a-key",
		transcriptindex.ItemKey("turn_1", appwire.ThreadItemPosition{Entry: 0, Item: 0}), // header
	} {
		entry, err := parseSourceItemKey(raw)
		if err == nil {
			t.Fatalf("parseSourceItemKey(%q) = %d with no error, want a refusal", raw, entry)
		}
		if !strings.Contains(err.Error(), "sourceItemKey") {
			t.Fatalf("parseSourceItemKey(%q) error = %q, want it to name the offending parameter", raw, err)
		}
	}

	entry, err := parseSourceItemKey(transcriptindex.ItemKey("turn_4", appwire.ThreadItemPosition{Entry: 4, Item: 0}))
	if err != nil || entry != 4 {
		t.Fatalf("parseSourceItemKey(entry 4 key) = (%d, %v), want (4, nil)", entry, err)
	}
}

// TestHubRPCThreadForkAtItemKeyCutsThatEntry (the key-addressed twin of kata
// 0jhh) pins that thread/fork resolves sourceItemKey to the entry it names
// and cuts the child there, for a legacy transcript whose entries carry
// today's turn_<entryIndex> ids.
func TestHubRPCThreadForkAtItemKeyCutsThatEntry(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-fork-0000000000")
	// Three entries: 1 = USER "first task", 2 = ASSISTANT "first reply",
	// 3 = USER "second task".
	parentID := buildRPCParentSession(t, stateDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	hub := newHubRPCTestServer(t, hubcore.WebConfig{Past: past})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	thirdEntryKey := transcriptindex.ItemKey("turn_3", appwire.ThreadItemPosition{Entry: 3, Item: 0})
	resp, err := appwiretest.ThreadFork(context.Background(), client, appwire.ThreadForkParams{
		Ref:           "local:" + parentID,
		SourceItemKey: thirdEntryKey,
		DeferInput:    true,
	})
	if err != nil {
		t.Fatalf("ThreadFork(sourceItemKey=%q): %v", thirdEntryKey, err)
	}
	// The entry at index 3 is the one that got cut: its text comes back for the
	// composer instead of being replayed into the child.
	if resp.OriginalInput != "second task" {
		t.Fatalf("originalInput=%q, want %q — the fork cut a different entry than the one named", resp.OriginalInput, "second task")
	}
	childMeta, err := schema.LoadSessionMeta(stateDir, resp.Thread.ID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(child): %v", err)
	}
	if childMeta.DivergenceTurn != 3 {
		t.Fatalf("child DivergenceTurn=%d, want 3", childMeta.DivergenceTurn)
	}
	if childMeta.ParentSessionID != parentID {
		t.Fatalf("child ParentSessionID=%q, want %q", childMeta.ParentSessionID, parentID)
	}
	// "the child holds exactly the entries before it" (task brief): entry 3
	// is the divergence point, so the child must hold exactly the 2 entries
	// before it (USER "first task", ASSISTANT "first reply") and no more.
	if got := countTranscriptEntries(t, filepath.Join(stateDir, "sessions", resp.Thread.ID+".transcript.jsonl")); got != 2 {
		t.Fatalf("child transcript has %d entries, want 2 (exactly the entries before the forked one)", got)
	}

	// A key naming the ASSISTANT entry (entry 2) is refused: forking requires a
	// USER_INPUT entry. This is a refusal of the client's chosen item, not a
	// hub failure, so it must come back as InvalidParams rather than
	// InternalError — the same is true of the two refusals below.
	secondEntryKey := transcriptindex.ItemKey("turn_2", appwire.ThreadItemPosition{Entry: 2, Item: 0})
	_, err = appwiretest.ThreadFork(context.Background(), client, appwire.ThreadForkParams{
		Ref:           "local:" + parentID,
		SourceItemKey: secondEntryKey,
		DeferInput:    true,
	})
	if err == nil {
		t.Fatal("ThreadFork(sourceItemKey naming entry 2) succeeded; entry 2 is the assistant reply, not a user message")
	}

	assertInvalidParams(t, err, "sourceItemKey naming entry 2 (not USER_INPUT)")

	// A key whose ordinal names no entry in the parent transcript is refused.
	unknownEntryKey := transcriptindex.ItemKey("turn_99", appwire.ThreadItemPosition{Entry: 99, Item: 0})
	_, err = appwiretest.ThreadFork(context.Background(), client, appwire.ThreadForkParams{
		Ref:           "local:" + parentID,
		SourceItemKey: unknownEntryKey,
		DeferInput:    true,
	})
	if err == nil {
		t.Fatal("ThreadFork(sourceItemKey naming entry 99) succeeded; the parent transcript has only 3 entries")
	}
	assertInvalidParams(t, err, "sourceItemKey naming entry 99 (out of range)")

	// The header key names no turn at all.
	headerKey := transcriptindex.ItemKey("turn_1", appwire.ThreadItemPosition{Entry: 0, Item: 0})
	_, err = appwiretest.ThreadFork(context.Background(), client, appwire.ThreadForkParams{
		Ref:           "local:" + parentID,
		SourceItemKey: headerKey,
		DeferInput:    true,
	})
	if err == nil {
		t.Fatal("ThreadFork(sourceItemKey=header key) succeeded; the header names no turn")
	}
	assertInvalidParams(t, err, "sourceItemKey=header key")
}

// assertInvalidParams fails the test unless err decodes to an
// appwire.WireError carrying appwire.CodeInvalidParams, so a client can tell
// "you named a bad item" apart from a hub failure (InternalError).
func assertInvalidParams(t *testing.T, err error, label string) {
	t.Helper()
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("%s: error %v is not an appwire.WireError", label, err)
	}
	if wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("%s: error code = %d, want CodeInvalidParams (%d): %v", label, wireErr.Code, appwire.CodeInvalidParams, err)
	}
}

// TestHubRPCThreadForkAtItemKeyCutsNewFormatEntry is the new-format twin of
// TestHubRPCThreadForkAtItemKeyCutsThatEntry: entries carry the phase-2
// identity fields (schema.TurnFormatIdentity, a minted TurnID) instead of
// today's legacy turn_<entryIndex> numbering, and the fork still resolves the
// item key to the same 1-based entry ordinal.
func TestHubRPCThreadForkAtItemKeyCutsNewFormatEntry(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-fork-0000000001")
	parentID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeNewFormatForkParentSession(t, stateDir, parentID); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	hub := newHubRPCTestServer(t, hubcore.WebConfig{Past: past})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	// Entry 3 (ordinal 2) is the second USER_INPUT entry, minted under its own
	// new-format turn id "t_second" rather than a legacy turn_<entryIndex>.
	thirdEntryKey := transcriptindex.ItemKey("t_second", appwire.ThreadItemPosition{Entry: 3, Item: 0})
	resp, err := appwiretest.ThreadFork(context.Background(), client, appwire.ThreadForkParams{
		Ref:           "local:" + parentID,
		SourceItemKey: thirdEntryKey,
		DeferInput:    true,
	})
	if err != nil {
		t.Fatalf("ThreadFork(sourceItemKey=%q): %v", thirdEntryKey, err)
	}
	if resp.OriginalInput != "second task" {
		t.Fatalf("originalInput=%q, want %q", resp.OriginalInput, "second task")
	}
	childMeta, err := schema.LoadSessionMeta(stateDir, resp.Thread.ID)
	if err != nil {
		t.Fatalf("LoadSessionMeta(child): %v", err)
	}
	if childMeta.DivergenceTurn != 3 {
		t.Fatalf("child DivergenceTurn=%d, want 3", childMeta.DivergenceTurn)
	}
	if got := countTranscriptEntries(t, filepath.Join(stateDir, "sessions", resp.Thread.ID+".transcript.jsonl")); got != 2 {
		t.Fatalf("child transcript has %d entries, want 2 (exactly the entries before the forked one)", got)
	}
}

// countTranscriptEntries counts the "entry" records in a transcript file
// (excluding the header), so a fork test can assert the child holds exactly
// the entries before its divergence point rather than trusting DivergenceTurn
// alone.
func countTranscriptEntries(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open child transcript %s: %v", path, err)
	}
	defer f.Close()
	var record struct {
		Kind string `json:"kind"`
	}
	count := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		record.Kind = ""
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("unmarshal transcript line %q: %v", line, err)
		}
		if record.Kind == "entry" {
			count++
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan child transcript %s: %v", path, err)
	}
	return count
}

// writeNewFormatForkParentSession writes a three-entry transcript whose
// entries carry the phase-2 identity fields, mirroring
// buildRPCSessionWithWorkingDir's legacy three-entry shape (USER, ASSISTANT,
// USER) so the two tests are directly comparable.
func writeNewFormatForkParentSession(t *testing.T, stateDir, parentID string) error {
	t.Helper()
	workingDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		return err
	}
	writer, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", parentID+".transcript.jsonl"), transcript.Header{
		SessionID:  parentID,
		CreatedAt:  time.Now().UTC(),
		ProfileID:  "openai",
		Model:      "gpt-5",
		WorkingDir: workingDir,
	})
	if err != nil {
		return err
	}
	entries := []schema.Turn{
		withNewFormatIdentity(schema.NewTurn(schema.TurnUserInput, llm.User("first task")), "t_first"),
		withNewFormatIdentity(schema.NewTurn(schema.TurnAssistant, llm.Assistant("first reply")), "t_first"),
		withNewFormatIdentity(schema.NewTurn(schema.TurnUserInput, llm.User("second task")), "t_second"),
	}
	for _, turn := range entries {
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			return err
		}
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID:             parentID,
		ProfileID:      "openai",
		Model:          "gpt-5",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: workingDir},
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
		TurnCount:      2,
		OriginalPrompt: "second task",
	})
}

func withNewFormatIdentity(turn schema.Turn, turnID string) schema.Turn {
	turn.Format = schema.TurnFormatIdentity
	turn.TurnID = turnID
	return turn
}

func TestParseSourceItemKeyTrimsSurroundingWhitespace(t *testing.T) {
	key := transcriptindex.ItemKey("turn_2", appwire.ThreadItemPosition{Entry: 2, Item: 0})
	entry, err := parseSourceItemKey("  " + key + "  ")
	if err != nil || entry != 2 {
		t.Fatalf("parseSourceItemKey(padded entry 2 key) = (%d, %v), want (2, nil)", entry, err)
	}
}

func TestThreadForkRequiresTurnCapabilityOnlyForTurnScopedParams(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params appwire.ThreadForkParams
		want   bool
	}{
		{"whole-thread fork", appwire.ThreadForkParams{}, false},
		{"whitespace-only fields", appwire.ThreadForkParams{SourceItemKey: " ", EditedInput: " ", Label: " "}, false},
		{"source item key", appwire.ThreadForkParams{SourceItemKey: "1"}, true},
		{"edited input", appwire.ThreadForkParams{EditedInput: "x"}, true},
		{"label", appwire.ThreadForkParams{Label: "x"}, true},
		{"deferred input", appwire.ThreadForkParams{DeferInput: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := threadForkRequiresTurnCapability(tc.params); got != tc.want {
				t.Fatalf("threadForkRequiresTurnCapability = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLaunchSourceIDTrimsTheStartSourceAndIgnoresTheHarness(t *testing.T) {
	for _, tc := range []struct{ source, want string }{{"", ""}, {"evener", "evener"}, {" external ", "external"}} {
		if got := launchSourceID(appwire.ThreadStartParams{Source: tc.source, Harness: "runtime"}); got != tc.want {
			t.Errorf("launchSourceID(source %q) = %q, want %q", tc.source, got, tc.want)
		}
	}
}

func memoryTestSpawner(got *hubcore.SpawnRequest, threadID string) *fakeRPCSpawner {
	return &fakeRPCSpawner{
		spawn: func(_ context.Context, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
			*got = req
			return rendezvous.Entry{
				PID:       210,
				Protocol:  appwire.ProtocolVersion,
				SourceID:  "local",
				ThreadID:  threadID,
				SessionID: threadID,
			}, nil
		},
	}
}

// TestThreadStart_MemoryOverrideReachesSpawn pins the whole launch path for a
// per-session memory opt-out: the launch override survives layer resolution to
// the spawn request, and the argv the daemon receives names the disable flag.
func TestThreadStart_MemoryOverrideReachesSpawn(t *testing.T) {
	var got hubcore.SpawnRequest
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
		RunDir:  t.TempDir(),
		Spawner: memoryTestSpawner(&got, "th_memory_off"),
	}))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := appwiretest.ThreadStart(context.Background(), client, appwire.ThreadStartParams{
		Model: "openai/gpt-5",
		CWD:   "/tmp",
		LaunchOverrides: &appwire.LaunchConfigLayer{
			MemoryEnabled: new(false),
		},
	}); err != nil {
		t.Fatalf("ThreadStart: %v", err)
	}
	eff := got.Resolved.Effective
	if eff.MemoryEnabled == nil || *eff.MemoryEnabled {
		t.Fatalf("MemoryEnabled = %v at the spawn seam, want false", eff.MemoryEnabled)
	}
	args := launchconfig.ToArgs(got.Resolved)
	if !slices.Contains(args, "--disable-memory=true") {
		t.Fatalf("spawn argv %v, want --disable-memory=true", args)
	}
}

// TestThreadStart_MemoryEnabledOverGlobalDefault: a global layer that turns
// memory off must not strand the user — a per-launch override re-enables it,
// and the argv then carries the explicit enable, not the disable.
func TestThreadStart_MemoryEnabledOverGlobalDefault(t *testing.T) {
	launchRoot := t.TempDir()
	cwd := t.TempDir()
	c := newHubLaunchController(launchRoot, false)
	if _, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD:   cwd,
		Layer: "global",
		Config: appwire.LaunchConfigLayer{
			MemoryEnabled: new(false),
		},
	}); err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	var got hubcore.SpawnRequest
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
		RunDir:           t.TempDir(),
		LaunchConfigRoot: launchRoot,
		Spawner:          memoryTestSpawner(&got, "th_memory_on"),
	}))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := appwiretest.ThreadStart(context.Background(), client, appwire.ThreadStartParams{
		Model: "openai/gpt-5",
		CWD:   cwd,
		LaunchOverrides: &appwire.LaunchConfigLayer{
			MemoryEnabled: new(true),
		},
	}); err != nil {
		t.Fatalf("ThreadStart: %v", err)
	}
	eff := got.Resolved.Effective
	if eff.MemoryEnabled == nil || !*eff.MemoryEnabled {
		t.Fatalf("MemoryEnabled = %v, want launch true over global false", eff.MemoryEnabled)
	}
	args := launchconfig.ToArgs(got.Resolved)
	if !slices.Contains(args, "--disable-memory=false") {
		t.Fatalf("spawn argv %v, want --disable-memory=false", args)
	}
	if slices.Contains(args, "--disable-memory=true") {
		t.Fatalf("spawn argv %v, must not disable memory", args)
	}
}

// TestResumeRequestCarriesNoMemoryLaunchLayer pins the resume side of the
// opt-out contract: resume resolves launch layers for other options, and a
// session's memory state stays whatever its saved meta says. Carrying
// memory_enabled here would silently re-decide a settled choice.
func TestResumeRequestCarriesNoMemoryLaunchLayer(t *testing.T) {
	// The launch root holds a global layer that disables memory and turns on
	// api_log: a resume that consulted memory_enabled the way it consults
	// api_log would carry the disable into a session whose saved meta already
	// settled the choice.
	launchRoot := t.TempDir()
	cwd := t.TempDir()
	c := newHubLaunchController(launchRoot, false)
	if _, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD:   cwd,
		Layer: "global",
		Config: appwire.LaunchConfigLayer{
			MemoryEnabled: new(false),
			APILog:        new(true),
		},
	}); err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	past := hubcore.NewPastIndex("")
	id := identifier.MustNewSessionID()
	past.SeedForTest([]schema.SessionMeta{{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-test",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: cwd},
	}})
	req, err := resumeRequestForConfig(hubcore.WebConfig{Past: past, LaunchConfigRoot: launchRoot}, id)
	if err != nil {
		t.Fatalf("resumeRequestForConfig: %v", err)
	}
	if req.Resolved.Effective.Model == "" {
		t.Fatal("resume request carries no model; the meta-driven branch did not run")
	}
	if req.Resolved.Effective.APILog == nil || !*req.Resolved.Effective.APILog {
		t.Fatal("resume request carries no api_log; the launch layer resolution did not run")
	}
	if req.Resolved.Effective.MemoryEnabled != nil {
		t.Fatalf("resume Resolved.MemoryEnabled = %v, want nil: resume leaves memory to the session's saved meta", req.Resolved.Effective.MemoryEnabled)
	}
	if args := buildResumeArgs(req); slices.ContainsFunc(args, func(arg string) bool { return strings.Contains(arg, "disable-memory") }) {
		t.Fatalf("resume argv %v, want no memory token: the session's saved meta keeps the choice", args)
	}
}

func TestHostSandboxFloor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		host   string
		launch string
		wantOK bool
	}{
		{"host unset", "", "", true},
		{"host off", "off", "off", true},
		{"launch unset inherits", "restricted", "", true},
		{"launch matches", "restricted", "restricted", true},
		{"launch off", "restricted", "off", false},
		{"launch weakens reads", "restricted", "workspace-write", false},
		{"launch tightens writes", "workspace-write", "read-only", true},
		{"incomparable modes", "read-only", "restricted", false},
		{"launch tightens", "workspace-write", "restricted", true},
		{"invalid host mode keeps spawn diagnostics", "restrcted", "off", true},
		{"invalid launch mode", "restricted", "restrcted", false},
		{"whitespace launch mode", "restricted", "   ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := launchconfig.Resolved{Layers: map[launchconfig.LayerName]launchconfig.Layer{
				launchconfig.LayerGlobal: {Sandbox: tc.host},
				launchconfig.LayerLaunch: {Sandbox: tc.launch},
			}}
			err := enforceHostSandboxFloor(resolved)
			if tc.wantOK && err != nil {
				t.Fatalf("enforceHostSandboxFloor(%q, %q): %v", tc.host, tc.launch, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("enforceHostSandboxFloor(%q, %q) accepted a weaker launch", tc.host, tc.launch)
			}
		})
	}
}

func TestThreadStartRefusesLaunchSandboxWeakerThanHost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		launch string
	}{
		{"weaker mode", "off"},
		{"unparseable mode", "restrcted"},
		{"whitespace-only mode", "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolve := hubResolveLaunch
			hubResolveLaunch = func(string, string, launchconfig.Layer) (launchconfig.Resolved, error) {
				return launchconfig.Resolved{
					Effective: launchconfig.Layer{Model: "openai/gpt-5", Sandbox: tc.launch},
					Layers: map[launchconfig.LayerName]launchconfig.Layer{
						launchconfig.LayerGlobal: {Sandbox: "restricted"},
						launchconfig.LayerLaunch: {Sandbox: tc.launch},
					},
				}, nil
			}
			t.Cleanup(func() { hubResolveLaunch = resolve })

			spawned := false
			cfg := hubcore.WebConfig{
				LaunchConfigRoot: t.TempDir(),
				Spawner: &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
					spawned = true
					return rendezvous.Entry{}, appwire.Unavailable("stop after spawn")
				}},
			}
			_, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
				Model:           "openai/gpt-5",
				CWD:             t.TempDir(),
				LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: tc.launch},
			})
			if spawned {
				t.Fatal("a refused launch override reached the spawner")
			}
			wire, _ := wireErrorData(t, err)
			if wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("refusal code=%d, want %d: %v", wire.Code, appwire.CodeInvalidParams, err)
			}
		})
	}
}

// ctxHonoringSource wraps scriptedAppSource with a ReadThread that behaves
// like a real network call — it fails once the context it was given has been
// canceled (the base fake has no ctx hook for reads). Turn behavior is
// scripted per test through the base fake's startTurn closure.
type ctxHonoringSource struct {
	*scriptedAppSource
	readErr error
}

func (s *ctxHonoringSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if err := ctx.Err(); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	if s.readErr != nil {
		return appwire.ThreadReadResponse{}, s.readErr
	}
	return s.scriptedAppSource.ReadThread(ctx, params)
}

// disconnectingSpawner simulates the client dropping its connection while the
// spawn is in flight, after the mutation has been admitted.
type disconnectingSpawner struct {
	recordingSpawner
	disconnect context.CancelFunc
}

func (d *disconnectingSpawner) Spawn(ctx context.Context, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
	d.disconnect()
	return d.recordingSpawner.Spawn(ctx, req)
}

// startShieldedThread runs hubThreadStart with the fixed launch scaffolding
// the shield tests share; only ctx, the spawner, and the source vary.
func startShieldedThread(ctx context.Context, t *testing.T, spawner hubcore.Spawner, src appsource.Source) (appwire.ThreadStartResponse, error) {
	t.Helper()
	cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir(), PluginRoot: t.TempDir(), Spawner: spawner}
	sources := appsource.NewRegistry()
	sources.Add(src)
	return hubThreadStart(ctx, cfg, sources, appwire.ThreadStartParams{
		CWD:   t.TempDir(),
		Model: "openai/gpt-5",
		Input: []appwire.InputItem{{Type: "input_text", Text: "hello"}},
	})
}

// TestThreadStart_DisconnectMidSequenceStillCompletesThread pins the admitted-
// request contract for thread/start: once the mutation is admitted, a client
// disconnect must not abandon the spawn → read → initial-turn sequence
// half-progressed. The thread completes fully formed (including the initial
// turn) so reconnect resync finds it via thread/list.
func TestThreadStart_DisconnectMidSequenceStillCompletesThread(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &ctxHonoringSource{scriptedAppSource: &scriptedAppSource{
		id:     "local",
		thread: appwire.Thread{ID: "T1"},
		startTurn: func(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			if err := ctx.Err(); err != nil {
				return appwire.TurnStartResponse{}, err
			}
			return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn-1"}}, nil
		},
	}}

	resp, err := startShieldedThread(ctx, t, &disconnectingSpawner{disconnect: cancel}, src)
	if err != nil {
		t.Fatalf("thread/start abandoned after mid-sequence disconnect: %v", err)
	}
	if resp.Thread.ID != "T1" {
		t.Fatalf("thread read did not complete after disconnect: %+v", resp.Thread)
	}
	if resp.Turn.ID != "turn-1" {
		t.Fatalf("initial turn abandoned after disconnect: %+v", resp.Turn)
	}
}

// TestThreadStart_DetachedSequenceDeadlineBoundsAWedge pins the lifecycle
// bound the shield must keep: WithoutCancel may not leave the admitted
// sequence unbounded. A daemon that never answers the initial turn is cut off
// by the detached deadline instead of parking the worker forever.
func TestThreadStart_DetachedSequenceDeadlineBoundsAWedge(t *testing.T) {
	orig := threadStartDetachedTimeout
	threadStartDetachedTimeout = 100 * time.Millisecond
	t.Cleanup(func() { threadStartDetachedTimeout = orig })

	src := &ctxHonoringSource{scriptedAppSource: &scriptedAppSource{
		id:     "local",
		thread: appwire.Thread{ID: "T1"},
		startTurn: func(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			// A wedged daemon: never answers, only honors cancellation.
			<-ctx.Done()
			return appwire.TurnStartResponse{}, ctx.Err()
		},
	}}

	done := make(chan error, 1)
	go func() {
		_, err := startShieldedThread(context.Background(), t, &recordingSpawner{}, src)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded from the detached bound", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("thread/start hung on a wedged daemon; detached sequence has no effective deadline")
	}
}

// TestThreadStart_ShutdownAtEachAwaitPointConverges simulates hub shutdown
// biting at each await point of the detached sequence (spawn, read, initial
// turn) and pins that the handler always concludes with a state reconnect
// resync can converge on — never a hang, never a half-finished response that
// hides the spawned thread.
func TestThreadStart_ShutdownAtEachAwaitPointConverges(t *testing.T) {
	failingTurn := func(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		return appwire.TurnStartResponse{}, errors.New("connection closed: shutting down")
	}

	t.Run("spawn", func(t *testing.T) {
		// Shutdown during the rendezvous wait: the spawn errors out. The
		// handler reports it; a daemon that did launch stays discoverable
		// via the roster on restart (accepted retry residue).
		turnStarted := false
		src := &ctxHonoringSource{scriptedAppSource: &scriptedAppSource{
			id: "local", thread: appwire.Thread{ID: "T1"},
			startTurn: func(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
				turnStarted = true
				return appwire.TurnStartResponse{}, nil
			},
		}}
		spawner := &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
			return rendezvous.Entry{}, errors.New("rendezvous wait aborted: shutting down")
		}}
		if _, err := startShieldedThread(context.Background(), t, spawner, src); err == nil {
			t.Fatal("spawn failure swallowed; want loud error")
		}
		if turnStarted {
			t.Fatal("initial turn ran despite failed spawn")
		}
	})

	t.Run("read", func(t *testing.T) {
		// A failed read between spawn and turn (e.g. the daemon connection
		// died): the spawn already happened, so the handler must degrade to
		// the thread ref it knows — not abandon — and the client (or resync)
		// can then find the spawned session.
		src := &ctxHonoringSource{
			scriptedAppSource: &scriptedAppSource{
				id: "local", thread: appwire.Thread{ID: "T1"},
				startTurn: func(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
					return appwire.TurnStartResponse{Turn: appwire.Turn{ID: "turn-1"}}, nil
				},
			},
			readErr: errors.New("connection closed: shutting down"),
		}
		resp, err := startShieldedThread(context.Background(), t, &recordingSpawner{}, src)
		if err != nil {
			t.Fatalf("read-leg failure must degrade, not abandon: %v", err)
		}
		if resp.Thread.ID == "" {
			t.Fatalf("degraded response lost the spawned thread: %+v", resp.Thread)
		}
	})

	t.Run("initialTurn", func(t *testing.T) {
		// Shutdown between read and initial turn: the turn fails loudly.
		// The thread itself is fully spawned and readable, so resync
		// converges via thread/list; only the initial input needs a retry.
		src := &ctxHonoringSource{scriptedAppSource: &scriptedAppSource{
			id: "local", thread: appwire.Thread{ID: "T1"}, startTurn: failingTurn,
		}}
		if _, err := startShieldedThread(context.Background(), t, &recordingSpawner{}, src); err == nil {
			t.Fatal("initial-turn failure swallowed; want loud error")
		}
	})
}
