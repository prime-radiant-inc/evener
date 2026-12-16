package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/execsupport/valueexpr"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
)

// seedColdDelegate writes one idle delegate with the given brief fields to the
// past thread's delegates journal and returns its session id.
func seedColdDelegate(t *testing.T, cfg hubcore.WebConfig, params appwire.ThreadReadParams, task, description string) string {
	t.Helper()
	sessionID := strings.TrimPrefix(params.Ref, "local:")
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry missing")
	}
	path := filepath.Join(entry.StateDir, "sessions", sessionID, "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	descriptor := map[string]any{
		"child_session_id": "child-cold", "transcript_ref": "local:child-cold", "owner_session_id": sessionID,
		"task": task, "description": description, "agent_type": "explorer", "resolved_profile_id": "openai", "resolved_model": "gpt-5",
		"tool_name_ceiling": []string{"communicate"}, "delegation_allowance": 2, "parent_watch_granted": true, "resumable": true, "config": map[string]any{},
	}
	childWriter, err := transcript.NewWriter(filepath.Join(entry.StateDir, "sessions", "child-cold.transcript.jsonl"), transcript.Header{
		SessionID:       "child-cold",
		ParentSessionID: sessionID,
		ProfileID:       "openai",
		Model:           "gpt-5",
	})
	if err != nil {
		t.Fatalf("create child transcript: %v", err)
	}
	if err := childWriter.Close(); err != nil {
		t.Fatalf("close child transcript: %v", err)
	}
	batch, err := json.Marshal(map[string]any{"events": []any{map[string]any{
		"kind": "delegate_created", "seq": 1, "ts": time.Unix(10, 0).UTC(), "delegate_id": "dlg_cold", "created": map[string]any{"descriptor": descriptor},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	rawJournal := append([]byte("{\"version\":1}\n"), append(batch, '\n')...)
	if err := os.WriteFile(path, rawJournal, 0o600); err != nil {
		t.Fatal(err)
	}
	return sessionID
}

func TestAppThreadReadColdDelegatesMatchReconnectedDetailedStatus(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	sessionID := seedColdDelegate(t, cfg, params, "cold task", "cold description")

	thread, found := requirePastThreadForRead(t, cfg, params)
	if !found {
		t.Fatal("past thread not found")
	}
	if thread.Evener.Diagnostics == nil || len(thread.Evener.Diagnostics.Delegates) != 1 {
		t.Fatalf("cold thread delegates = %+v", thread.Evener.Diagnostics)
	}
	got := thread.Evener.Diagnostics.Delegates[0]
	if got.DelegateID != "dlg_cold" || got.ChildSessionID != "child-cold" || got.TranscriptRef != "local:child-cold" ||
		got.OwnerSessionID != sessionID || got.Type != "delegate" || got.Lifecycle != "idle" || got.Phase != "idle" || got.ProjectionRevision != 1 ||
		got.Task != "cold task" || got.Description != "cold description" || got.DelegationAllowance != 2 || !got.ParentWatchGranted {
		t.Fatalf("cold stable delegate = %+v", got)
	}
}

func TestAppThreadReadColdDelegateRosterCapsBriefStoredTwice(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	brief := strings.Repeat("Investigate the flaky scheduler. ", 200)
	seedColdDelegate(t, cfg, params, brief, brief)

	thread, found := requirePastThreadForRead(t, cfg, params)
	if !found {
		t.Fatal("past thread not found")
	}
	got := thread.Evener.Diagnostics.Delegates[0]
	if got.Description != "" || got.Task == "" || !strings.HasPrefix(brief, strings.TrimSuffix(got.Task, "…")) ||
		len([]rune(got.Task)) > appwire.DelegateRosterTextMaxRunes {
		t.Fatalf("cold roster label = task %d runes, description %d runes; want one capped copy", len([]rune(got.Task)), len([]rune(got.Description)))
	}
}

func TestPastThreadReadCarriesSkillCatalog(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = %v, %v", err, ok)
	}
	if thread.Evener.Diagnostics == nil {
		t.Fatal("past thread has no diagnostics")
	}
	for _, want := range []string{"building-js-workbenches", "doctoring-evener", "project-skill", "extra-skill", "fixture-plugin:plugin-skill", "gardening-memory"} {
		if !hasSkill(thread.Evener.Diagnostics.Skills, want) {
			t.Fatalf("skills = %+v, missing %q", thread.Evener.Diagnostics.Skills, want)
		}
	}
	wantNames := []string{"building-js-workbenches", "doctoring-evener", "extra-skill", "fixture-plugin:plugin-skill", "gardening-memory", "project-skill"}
	if len(thread.Evener.Diagnostics.Skills) != len(wantNames) {
		t.Fatalf("skill catalog = %+v, want exactly %d entries", thread.Evener.Diagnostics.Skills, len(wantNames))
	}
	for i, want := range wantNames {
		if got := thread.Evener.Diagnostics.Skills[i].Name; got != want {
			t.Fatalf("skill catalog order = %+v, want %v", thread.Evener.Diagnostics.Skills, wantNames)
		}
	}
	descriptions := map[string]string{
		"extra-skill":                 "extra description",
		"fixture-plugin:plugin-skill": "plugin description",
		"project-skill":               "project description",
		"doctoring-evener":            "extra override",
	}
	for _, got := range thread.Evener.Diagnostics.Skills {
		if (got.Name == "gardening-memory" || got.Name == "building-js-workbenches") && strings.TrimSpace(got.Description) == "" {
			t.Fatalf("%s description must be nonempty", got.Name)
		}
		if want, ok := descriptions[got.Name]; ok && got.Description != want {
			t.Fatalf("%s description = %q, want %q", got.Name, got.Description, want)
		}
	}
	for _, got := range thread.Evener.Diagnostics.Skills {
		if strings.Contains(got.Name, string(filepath.Separator)) {
			t.Fatalf("skill metadata contains a path: %+v", got)
		}
	}
}

// TestPastThreadReadAdvertisesSkillInputAlongsideCatalog pins the pair the
// composer's skill gate reads: a past read that attaches the session's skill
// catalog must also advertise skillInput. Withholding it made the web
// composer offer those skills and then refuse them for sessions that support
// skills the moment they are live again; why the advertisement is safe lives
// at pastThreadCapabilities.
func TestPastThreadReadAdvertisesSkillInputAlongsideCatalog(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = %v, %v", err, ok)
	}
	if thread.Evener.Diagnostics == nil || len(thread.Evener.Diagnostics.Skills) == 0 {
		t.Fatalf("past thread skill catalog = %+v, want the fixture catalog", thread.Evener.Diagnostics)
	}
	if !thread.Evener.Capabilities.SkillInput {
		t.Fatalf("past thread capabilities = %+v, want skillInput so the composer's gate matches the catalog it serves", thread.Evener.Capabilities)
	}
}

func TestPastThreadReadResponseCarriesSkillCatalog(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	response, ok, err := pastThreadReadResponse(context.Background(), cfg, appwire.ThreadReadParams{
		Ref: "local:" + entry.Row().ID, IncludeTurns: true, ItemLimit: 1,
	})
	if err != nil || !ok {
		t.Fatalf("pastThreadReadResponse = %v, %v", err, ok)
	}
	if response.Thread.Evener.Diagnostics == nil || !hasSkill(response.Thread.Evener.Diagnostics.Skills, "fixture-plugin:plugin-skill") {
		t.Fatalf("bounded response diagnostics = %+v", response.Thread.Evener.Diagnostics)
	}
}

func TestPastThreadSkillCatalogLayerPrecedence(t *testing.T) {
	isolateThreadSkillHome(t)
	t.Run("project overrides embedded", func(t *testing.T) {
		workingDir := t.TempDir()
		writeSkillFixture(t, filepath.Join(workingDir, "skills"), "doctoring-evener", "project wins")
		got := discoverPastThreadSkillsForEntry(t, pastEntryWithMeta(t, schema.SessionMeta{EnvInfo: schema.EnvironmentInfo{WorkingDir: workingDir}}))
		if description := skillDescription(got.Skills, "doctoring-evener"); description != "project wins" {
			t.Fatalf("project-over-embedded description = %q", description)
		}
	})

	t.Run("skills dirs override project", func(t *testing.T) {
		workingDir, extraDir := t.TempDir(), t.TempDir()
		writeSkillFixture(t, filepath.Join(workingDir, "skills"), "layered-skill", "project value")
		writeSkillFixture(t, extraDir, "layered-skill", "extra value")
		got := discoverPastThreadSkillsForEntry(t, pastEntryWithMeta(t, schema.SessionMeta{
			EnvInfo: schema.EnvironmentInfo{WorkingDir: workingDir}, Config: schema.ConfigSnapshot{SkillsDirs: []string{extraDir}},
		}))
		if description := skillDescription(got.Skills, "layered-skill"); description != "extra value" {
			t.Fatalf("SkillsDirs-over-project description = %q", description)
		}
	})

	t.Run("plugin metadata is canonical", func(t *testing.T) {
		pluginDir := writeThreadSkillPlugin(t, t.TempDir(), "metadata-plugin", "plugin-skill", "plugin value")
		got := discoverPastThreadSkillsForEntry(t, pastEntryWithMeta(t, schema.SessionMeta{Config: schema.ConfigSnapshot{PluginDirs: []string{pluginDir}}}))
		if description := skillDescription(got.Skills, "metadata-plugin:plugin-skill"); description != "plugin value" {
			t.Fatalf("plugin description = %q", description)
		}
	})
}

func TestPastThreadSkillCatalogIncludesAutomaticUserSkills(t *testing.T) {
	isolateThreadSkillHome(t)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	workingDir := t.TempDir()
	writeSkillFixture(t, filepath.Join(xdg, "evener", "skills"), "cold-user-skill", "user description")
	writeSkillFixture(t, filepath.Join(xdg, "evener", "skills"), "doctoring-evener", "user override")

	got := discoverPastThreadSkillsForEntry(t, pastEntryWithMeta(t, schema.SessionMeta{
		EnvInfo: schema.EnvironmentInfo{WorkingDir: workingDir},
	}))
	if description := skillDescription(got.Skills, "cold-user-skill"); description != "user description" {
		t.Fatalf("automatic user skill description = %q, want %q", description, "user description")
	}
	if description := skillDescription(got.Skills, "doctoring-evener"); description != "user override" {
		t.Fatalf("automatic user override description = %q, want %q", description, "user override")
	}
}

func TestPastThreadSkillCatalogUsesFirstDuplicatePlugin(t *testing.T) {
	isolateThreadSkillHome(t)
	root := t.TempDir()
	first := writeThreadSkillPlugin(t, root, "duplicate-plugin", "same-skill", "first value")
	second := writeThreadSkillPlugin(t, root, "duplicate-plugin", "same-skill", "second value")
	got := discoverPastThreadSkillsForEntry(t, pastEntryWithMeta(t, schema.SessionMeta{Config: schema.ConfigSnapshot{PluginDirs: []string{first, second}}}))
	if description := skillDescription(got.Skills, "duplicate-plugin:same-skill"); description != "first value" {
		t.Fatalf("duplicate plugin description = %q, want first plugin value", description)
	}
}

func TestPastThreadSkillCatalogUsesFirstManifestDuplicatePlugin(t *testing.T) {
	isolateThreadSkillHome(t)
	root := t.TempDir()
	first := writeThreadSkillPlugin(t, root, "successful-duplicate", "same-skill", "broken first")
	writeSkillFile(t, filepath.Join(first, "commands", "broken.md"), "---\ndescription: [\n---\nbody")
	writeSkillFile(t, filepath.Join(first, "agents", "broken.md"), "---\ndescription: [\n---\nbody")
	writeSkillFile(t, filepath.Join(first, "hooks", "hooks.json"), "{not json")
	second := writeThreadSkillPlugin(t, root, "successful-duplicate", "same-skill", "valid later")
	if _, err := plugin.Load(first); err == nil {
		t.Fatal("broken first duplicate unexpectedly loaded")
	}
	if _, err := plugin.Load(second); err != nil {
		t.Fatalf("valid later duplicate failed to load: %v", err)
	}
	loaded, skipped := plugin.LoadAllFailSoft([]string{first, second})
	if len(loaded) != 0 || len(skipped) != 2 || skipped[1].Name != "successful-duplicate" {
		t.Fatalf("startup duplicate selection = loaded=%+v skipped=%+v, want first manifest selected then skipped", loaded, skipped)
	}

	got := discoverPastThreadSkillsForEntry(t, pastEntryWithMeta(t, schema.SessionMeta{Config: schema.ConfigSnapshot{
		PluginDirs: []string{first, second},
	}}))
	if description := skillDescription(got.Skills, "successful-duplicate:same-skill"); description != "broken first" {
		t.Fatalf("first-manifest duplicate description = %q, want broken first", description)
	}
}

func TestPastThreadSkillLoaderIgnoresMalformedPluginComponents(t *testing.T) {
	isolateThreadSkillHome(t)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{name: "commands", setup: func(t *testing.T, dir string) {
			writeSkillFile(t, filepath.Join(dir, "commands", "broken.md"), "---\ndescription: [\n---\nbody")
		}},
		{name: "agents", setup: func(t *testing.T, dir string) {
			writeSkillFile(t, filepath.Join(dir, "agents", "broken.md"), "---\ndescription: [\n---\nbody")
		}},
		{name: "hooks", setup: func(t *testing.T, dir string) {
			writeSkillFile(t, filepath.Join(dir, "hooks", "hooks.json"), "{not json")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeThreadSkillPlugin(t, t.TempDir(), "malformed-plugin", "valid-skill", "valid value")
			tc.setup(t, dir)
			if instance, err := plugin.Load(dir); err == nil && len(instance.SkippedComponents) == 0 {
				t.Fatal("full plugin loader unexpectedly accepted malformed component")
			}
			got := discoverPastThreadSkillsForEntry(t, pastEntryWithMeta(t, schema.SessionMeta{Config: schema.ConfigSnapshot{PluginDirs: []string{dir}}}))
			if description := skillDescription(got.Skills, "malformed-plugin:valid-skill"); description != "valid value" {
				t.Fatalf("skill-only loader lost valid skill: description=%q catalog=%+v", description, got)
			}
		})
	}
}

func TestPastThreadReadCarriesExistingDelegateDiagnosticAlongsideSkills(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	delegateDir := filepath.Join(entry.StateDir, "sessions", entry.Row().ID)
	if err := os.MkdirAll(delegateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	descriptor := map[string]any{
		"child_session_id": entry.Row().ID, "transcript_ref": "local:" + entry.Row().ID,
		"owner_session_id": entry.Row().ID, "task": "fixture task", "description": "fixture description",
		"agent_type": "explorer", "resumable": true,
		"tool_name_ceiling": []string{"communicate"},
		"config":            map[string]any{},
	}
	batch, err := json.Marshal(map[string]any{"events": []any{map[string]any{
		"kind": "delegate_created", "seq": 1, "ts": time.Unix(10, 0).UTC(),
		"delegate_id": "dlg_fixture", "created": map[string]any{"descriptor": descriptor},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	journal := append([]byte("{\"version\":1}\n"), append(batch, '\n')...)
	if err := os.WriteFile(filepath.Join(delegateDir, "delegates.jsonl"), journal, 0o600); err != nil {
		t.Fatal(err)
	}

	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = %v, %v", err, ok)
	}
	if thread.Evener.Diagnostics == nil || len(thread.Evener.Diagnostics.Delegates) != 1 ||
		!hasSkill(thread.Evener.Diagnostics.Skills, "project-skill") {
		t.Fatalf("diagnostics = %+v", thread.Evener.Diagnostics)
	}
}

// TestPastThreadReadCarriesDelegateDiagnosticEvenWithZeroDelegates is the
// wire-level test proving pastEntryThread's containment behavior actually
// reaches API consumers: degrading a corrupt shared delegates.jsonl to zero
// delegates plus a diagnostic string, rather than hard-failing (see agent's
// TestLoadSessionDelegateStatus_OversizedDelegateJournalLineDegradesWithDiagnosticInsteadOfFailing,
// which proves the AGENT-side half of this), must still surface that
// diagnostic on the WIRE even though there is no delegate left to attach it
// to. This drives that exact containment case (an unterminated trailing
// batch line, decoding to zero delegates with a delegate_journal_torn_tail
// diagnostic -- cheaper to construct here than the oversized-line case, but
// goes through the identical scanRootDelegateState degrade-to-diagnostic
// path already proven above) all the way through pastThreadForRead, and
// asserts the diagnostic lands on the actual appwire.Thread payload's
// EvenerDiagnostics.DelegateDiagnostics field -- the wire itself, not an
// internal agent.LoadSessionDelegateStatus return value.
func TestPastThreadReadCarriesDelegateDiagnosticEvenWithZeroDelegates(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	delegateDir := filepath.Join(entry.StateDir, "sessions", entry.Row().ID)
	if err := os.MkdirAll(delegateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A valid, terminated version header followed by an unterminated
	// trailing batch line (no closing bracket, no newline): delegatestore's
	// ScanEventsFrom treats ANY unterminated final line as a torn tail
	// (discarded whole, never decoded, regardless of its partial content),
	// so this decodes to zero events -- zero delegates -- with a
	// delegate_journal_torn_tail diagnostic, exactly the "corrupt shared
	// journal, no delegates to attach a per-delegate diagnostic to" shape
	// the oversized-line case also produces, without needing a real 128 MiB
	// fixture line.
	journal := []byte("{\"version\":1}\n{\"events\":[{\"seq\":1")
	if err := os.WriteFile(filepath.Join(delegateDir, "delegates.jsonl"), journal, 0o600); err != nil {
		t.Fatal(err)
	}

	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead = %v, %v", err, ok)
	}
	if thread.Evener.Diagnostics == nil {
		t.Fatal("Diagnostics is nil, want it populated with a delegate-subsystem diagnostic")
	}
	if len(thread.Evener.Diagnostics.Delegates) != 0 {
		t.Fatalf("Delegates = %+v, want empty (nothing survives a torn tail with no complete batch before it)", thread.Evener.Diagnostics.Delegates)
	}
	found := false
	for _, d := range thread.Evener.Diagnostics.DelegateDiagnostics {
		if strings.Contains(d, "torn_tail") {
			found = true
		}
	}
	if !found {
		t.Fatalf("DelegateDiagnostics = %v, want one naming the torn tail -- the wire response must carry this even though delegates is empty", thread.Evener.Diagnostics.DelegateDiagnostics)
	}
}

func hasSkill(skills []appwire.EvenerSkillInfo, name string) bool {
	for _, skill := range skills {
		if skill.Name == name {
			return true
		}
	}
	return false
}

func seedPastSessionWithSkillFixtures(t *testing.T) (hubcore.WebConfig, hubcore.PastEntry) {
	t.Helper()
	isolateThreadSkillHome(t)
	root := t.TempDir()
	workingDir := filepath.Join(root, "project")
	extraDir := filepath.Join(root, "extra-skills")
	pluginDir := filepath.Join(root, "plugin")
	writeSkillFixture(t, filepath.Join(workingDir, "skills"), "project-skill", "project description")
	writeSkillFixture(t, filepath.Join(workingDir, "skills"), "doctoring-evener", "project override")
	writeSkillFixture(t, extraDir, "extra-skill", "extra description")
	writeSkillFixture(t, extraDir, "doctoring-evener", "extra override")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`{"name":"fixture-plugin","mcpServers":123}`)
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	writeSkillFixture(t, filepath.Join(pluginDir, "skills"), "plugin-skill", "plugin description")

	stateDir := filepath.Join(root, "state", "projects", "project-repo-0000000000")
	sessionID := "02wMz5Txv5aIxgf9yVdd0N"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: sessionID, ProfileID: "openai", Model: "gpt-5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: workingDir},
		Config:    schema.ConfigSnapshot{SkillsDirs: []string{extraDir}, PluginDirs: []string{pluginDir}},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{SessionID: sessionID, CreatedAt: now, ProfileID: "openai", Model: "gpt-5"})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	indexPastTranscriptForTest(t, stateDir, sessionID)
	idx := newRebuiltPastIndex(t, filepath.Join(root, "state", "projects", "*"))
	entry, ok := idx.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	return hubcore.WebConfig{Past: idx}, entry
}

func writeSkillFixture(t *testing.T, parent, name, description string) {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: " + name + "\ndescription: " + description + "\n---\nfixture body\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeThreadSkillPlugin(t *testing.T, root, pluginName, skillName, description string) string {
	t.Helper()
	dir := filepath.Join(root, pluginName+"-"+strings.ReplaceAll(description, " ", "-"))
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"), []byte(`{"name":"`+pluginName+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSkillFixture(t, filepath.Join(dir, "skills"), skillName, description)
	return dir
}

func writeSkillFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func skillDescription(skills []appwire.EvenerSkillInfo, name string) string {
	for _, skill := range skills {
		if skill.Name == name {
			return skill.Description
		}
	}
	return ""
}

func TestHubThreadReadDelegateIsReadOnly(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	sessionID := strings.TrimPrefix(params.Ref, "local:")
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry missing")
	}
	jobsPath := filepath.Join(entry.StateDir, "sessions", sessionID, "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(jobsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"kind":"job_started","job_id":"job_readonly","type":"shell","owner_session_id":"` + sessionID + `","started_at":"2026-08-15T00:00:00Z"}` + "\n")
	if err := os.WriteFile(jobsPath, raw, 0o400); err != nil {
		t.Fatal(err)
	}
	fixed := time.Unix(1234, 0).UTC()
	if err := os.Chtimes(jobsPath, fixed, fixed); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := requirePastThreadForRead(t, cfg, params); !found {
		t.Fatal("past thread not found")
	}
	afterRaw, err := os.ReadFile(jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterRaw, raw) || before.Size() != after.Size() || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("thread read mutated jobs journal: before=%v/%v/%v after=%v/%v/%v", before.Size(), before.Mode(), before.ModTime(), after.Size(), after.Mode(), after.ModTime())
	}
}

func requirePastThreadForRead(t testing.TB, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (appwire.Thread, bool) {
	t.Helper()
	thread, found, err := pastThreadForRead(context.Background(), cfg, params)
	if err != nil {
		t.Fatalf("pastThreadForRead: %v", err)
	}
	return thread, found
}

func requirePastThreadReadResponse(t testing.TB, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, bool) {
	t.Helper()
	resp, found, err := pastThreadReadResponse(context.Background(), cfg, params)
	if err != nil {
		t.Fatalf("pastThreadReadResponse: %v", err)
	}
	return resp, found
}

func requirePastThreadTurnsList(t testing.TB, cfg hubcore.WebConfig, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, bool) {
	t.Helper()
	resp, found, err := pastThreadTurnsList(context.Background(), cfg, params)
	if err != nil {
		t.Fatalf("pastThreadTurnsList: %v", err)
	}
	return resp, found
}

func requirePastEntryTurns(t testing.TB, cfg hubcore.WebConfig, entry hubcore.PastEntry) []appwire.Turn {
	t.Helper()
	turns, err := pastEntryTurns(cfg, entry)
	if err != nil {
		t.Fatalf("pastEntryTurns: %v", err)
	}
	return turns
}

// pricingRegistry is the hermetic registry a past thread's dollar figures
// resolve through: the curated rows for one anthropic instance, offline,
// uncached, with no user layer and nothing from the developer's own state.
func pricingRegistry(tb testing.TB) *hubcore.ProviderRegistry {
	tb.Helper()
	stateRoot := tb.TempDir()
	holder := hubcore.NewProviderRegistry(func(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
		r, err := registry.Load(append([]registry.Option{
			registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
			registry.WithStateRoot(stateRoot),
			registry.WithEnv(func(string) (string, bool) { return "", false }),
			registry.WithInstances(map[string]registry.Provider{"anthropic": {APIKey: "test"}}),
		}, extra...)...)
		return r, nil, err
	})
	if err := holder.Reload(); err != nil {
		tb.Fatalf("registry: %v", err)
	}
	return holder
}

// The workspace and thread-list cost projections price a past session
// through the registry row the session recorded — a fact, not a
// credential: resolving it at full depth would execute a command-bearing
// credential from a pane the user only opened (spec §10.1). The cost must
// arrive with zero mints.
func TestPastEntryCostNeverMintsCommandCredential(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "token", nil
	}
	reg := hubcore.NewProviderRegistry(func(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
		r, err := registry.Load(append([]registry.Option{
			registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
			registry.WithStateRoot(t.TempDir()),
			registry.WithEnv(func(string) (string, bool) { return "", false }),
			registry.WithInstances(map[string]registry.Provider{"gw": {Base: "anthropic", APIKey: "$(gw-mint)"}}),
		}, extra...)...)
		return r, nil, err
	})
	if err := reg.Reload(); err != nil {
		t.Fatalf("registry: %v", err)
	}
	cfg := hubcore.WebConfig{Registry: reg}
	entry := pastEntryWithMeta(t, schema.SessionMeta{ProfileID: "gw", Model: "claude-opus-4-5"})
	cost := pastEntryCost(cfg, entry)
	if cost == nil {
		t.Fatal("the cost projection lost the row's cost along with the credential stage")
	}
	if runs != 0 {
		t.Fatalf("the cost projection executed the credential command %d time(s); pricing a past session is a read, and the hub never runs credential commands (spec §10.1)", runs)
	}
	// A legacy session recorded without a profile prices through the
	// default instance, the rule the full resolve always applied.
	legacy := pastEntryCost(cfg, pastEntryWithMeta(t, schema.SessionMeta{Model: "claude-opus-4-5"}))
	if legacy == nil {
		t.Fatal("a legacy session with an empty profile lost its cost; the default instance must price it")
	}
}

func requirePastEntryThread(t testing.TB, cfg hubcore.WebConfig, entry hubcore.PastEntry, includeTurns bool) appwire.Thread {
	t.Helper()
	thread, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), includeTurns)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}
	return thread
}

// TestPastEntryThreadStampsInstanceID pins the past-session read's
// EvenerThread.InstanceID. A session with no live daemon has no instance of its
// own, so the read must fall back to the thread id exactly as the daemon-backed
// read does (firstLocalNonEmpty(entry.InstanceID, threadID)). Both frontends key
// fork and queue affordances on instanceId, and the hub advertises forkFromTurn
// on these sessions, so the forkable past session a client trusts on the wire
// must carry one rather than read as undefined.
func TestPastEntryThreadStampsInstanceID(t *testing.T) {
	cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	thread, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}
	if thread.Evener.InstanceID != sessionID {
		t.Fatalf("instanceId = %q, want the thread id fallback %q", thread.Evener.InstanceID, sessionID)
	}
	if thread.Evener.AskPending {
		t.Fatalf("askPending = true for a past session with no live ask")
	}
}

func TestPastEntryThreadUsesOwnerInstanceForManagedDelegate(t *testing.T) {
	stateDir := t.TempDir()
	parentID := "parent-session"
	childID := "child-session"
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID: os.Getpid(), SourceID: "local", ThreadID: parentID, SessionID: parentID,
		InstanceID: "owner-instance", WorkspaceRef: "local:" + parentID, StateDir: stateDir,
	})
	roster := hubcore.NewRoster(runDir, liveSubagentProber{
		sessionID: parentID, runningSubagentIDs: []string{childID},
		runningSubagentState: map[string]string{childID: appwire.ThreadStatusActive},
	})
	roster.Refresh()
	cfg := hubcore.WebConfig{StateDir: stateDir, Roster: roster}
	now := time.Unix(1700000000, 0).UTC()
	entry := pastEntryWithDetail(t, stateDir, schema.SessionMeta{
		ID: childID, IsSubagent: true, ParentSessionID: parentID,
		ProfileID: "openai", Model: "gpt-5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		CreatedAt: now, UpdatedAt: now,
	})
	meta := pastThreadMeta(t, entry)
	for _, tc := range []struct {
		name string
		read func() (appwire.Thread, error)
	}{
		{"read", func() (appwire.Thread, error) { return pastEntryThread(t.Context(), cfg, entry, meta, false) }},
		{"degraded", func() (appwire.Thread, error) { return pastEntryThreadForDegradedRead(t.Context(), cfg, entry) }},
		{"skeleton", func() (appwire.Thread, error) { return pastEntryThreadSkeleton(t.Context(), cfg, entry) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			thread, err := tc.read()
			if err != nil {
				t.Fatal(err)
			}
			if thread.Evener.InstanceID != "owner-instance" {
				t.Fatalf("instanceId = %q, want owner instance", thread.Evener.InstanceID)
			}
			if thread.Status.Type != appwire.ThreadStatusActive {
				t.Fatalf("status = %q, want owner-reported active", thread.Status.Type)
			}
		})
	}
}

func TestPastThreadReadDoesNotReconcileDelegateFromActivationJob(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-repo-0000000000")
	parentID := "02wMz5Txv1C3Hut0M8GCeB"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions", parentID), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID:             parentID,
		ProfileID:      "openai",
		Model:          "gpt-5",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		CreatedAt:      now,
		UpdatedAt:      now,
		TurnCount:      1,
		OriginalPrompt: "inspect billing",
	}); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", parentID+".transcript.jsonl"), transcript.Header{
		SessionID: parentID,
		CreatedAt: now,
		ProfileID: "openai",
		Model:     "gpt-5",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	runningRaw := json.RawMessage(`{"job_id":"job_A","delegate_id":"dlg_A","status":"running","task":"inspect billing","transcript_ref":"local:child"}`)
	if _, err := w.Record(schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool, ToolCallID: "call_delegate", Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_delegate",
				Name:       "delegate",
				Content:    string(runningRaw),
				ToolState:  runningRaw,
			},
		}}},
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	writeHistoricalJobLog(t, filepath.Join(stateDir, "sessions", parentID, "jobs.jsonl"), now, "job_A")

	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	thread, ok := requirePastThreadForRead(t, hubcore.WebConfig{Past: idx}, appwire.ThreadReadParams{Ref: "local:" + parentID, IncludeTurns: true})
	if !ok {
		t.Fatal("past thread not found")
	}
	if len(thread.Turns) != 1 || len(thread.Turns[0].Items) != 1 {
		t.Fatalf("turns=%+v", thread.Turns)
	}
	item := thread.Turns[0].Items[0]
	if item.Status != appwire.TurnStatusCompleted {
		t.Fatalf("status=%q, want transcript-projected completed", item.Status)
	}
	if !bytes.Equal(item.Raw, runningRaw) {
		t.Fatalf("activation job mutated transcript raw: got %s want %s", item.Raw, runningRaw)
	}
}

func TestPastThreadReadProjectsThinkingFromTranscript(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-repo-0000000000")
	sessionID := "02wMz5Txv5aIxgf9yVdd0N"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions", sessionID), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "kimi",
		Model:     "kimi-for-coding",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		CreatedAt: now,
		UpdatedAt: now,
		TurnCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
		SessionID: sessionID,
		CreatedAt: now,
		ProfileID: "kimi",
		Model:     "kimi-for-coding",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Record(schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "Let me reason about this."}},
			{Kind: llm.ContentText, Text: "Here is the answer."},
		}},
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	thread, ok := requirePastThreadForRead(t, hubcore.WebConfig{Past: idx}, appwire.ThreadReadParams{Ref: "local:" + sessionID, IncludeTurns: true})
	if !ok {
		t.Fatal("past thread not found")
	}
	if len(thread.Turns) != 1 {
		t.Fatalf("turns=%+v", thread.Turns)
	}
	items := thread.Turns[0].Items
	if len(items) != 2 {
		t.Fatalf("expected reasoning + agentMessage, got %+v", items)
	}
	if items[0].Type != "reasoning" || items[0].Text != "Let me reason about this." {
		t.Fatalf("reasoning item=%+v", items[0])
	}
	if items[1].Type != "agentMessage" || items[1].Text != "Here is the answer." {
		t.Fatalf("agent message item=%+v", items[1])
	}
}

func TestPastThreadReadProjectsToolResultOutputImages(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-repo-0000000000")
	sessionID := "02wMz5Txv733WHFsVy66SR"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
		SessionID: sessionID,
		CreatedAt: now,
		ProfileID: "openai",
		Model:     "gpt-5",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'p', 'a', 'y'}
	if _, err := w.Record(schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool, ToolCallID: "call_img", Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID:     "call_img",
				Name:           "screenshot",
				Content:        "captured",
				ImageData:      png,
				ImageMediaType: "image/png",
			},
		}}},
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	thread, ok := requirePastThreadForRead(t, hubcore.WebConfig{Past: idx}, appwire.ThreadReadParams{Ref: "local:" + sessionID, IncludeTurns: true})
	if !ok {
		t.Fatal("past thread not found")
	}
	if len(thread.Turns) != 1 || len(thread.Turns[0].Items) != 1 {
		t.Fatalf("turns=%+v", thread.Turns)
	}
	item := thread.Turns[0].Items[0]
	wantSHA := imageSha(png)
	if len(item.OutputImages) != 1 {
		t.Fatalf("OutputImages=%+v, want one", item.OutputImages)
	}
	img := item.OutputImages[0]
	if img.Source != "tool-result" || img.Name != "screenshot" || img.MediaType != "image/png" || img.Size != int64(len(png)) || img.SHA != wantSHA || img.URL != "/s/"+sessionID+"/images/"+wantSHA {
		t.Fatalf("OutputImages[0]=%+v", img)
	}
}

// TestPastEntryTurns_StampsCostFromSessionModel verifies pastEntryTurns
// estimates each turn's Cost from the row the session's own recorded
// instance and model resolve to — usage alone (from the transcript) isn't
// enough to price a turn, since the cost lives on the registry row.
func TestPastEntryTurns_StampsCostFromSessionModel(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-repo-0000000000")
	sessionID := "01COST"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	w, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
		SessionID: sessionID,
		CreatedAt: now,
		ProfileID: "anthropic",
		Model:     "claude-opus-4-5",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Record(schema.Turn{
		Kind:    schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Here is the answer."}}},
		Usage:   llm.Usage{InputTokens: 100, OutputTokens: 50},
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entry := pastEntryWithDetail(t, stateDir, schema.SessionMeta{ID: sessionID, ProfileID: "anthropic", Model: "claude-opus-4-5"})
	cfg := hubcore.WebConfig{Registry: pricingRegistry(t)}
	turns := requirePastEntryTurns(t, cfg, entry)
	var found bool
	for _, turn := range turns {
		if turn.Usage == nil {
			continue
		}
		found = true
		if !strings.HasPrefix(turn.Cost, "~$") {
			t.Fatalf("turn.Cost=%q, want ~$ prefix", turn.Cost)
		}
	}
	if !found {
		t.Fatalf("no turn with usage found: %+v", turns)
	}

	// Flag day (spec §14.1): with no registry to resolve against there is no
	// fallback pricing table, so the same turns carry no cost at all.
	for _, turn := range requirePastEntryTurns(t, hubcore.WebConfig{}, entry) {
		if turn.Cost != "" {
			t.Fatalf("turn.Cost=%q with no registry, want empty", turn.Cost)
		}
	}
}

// TestEvenerUsageFromCumulative pins the nil-when-zero convention (mirrors
// evenerUsageFromLLM in cmd/evener/serve.go): an all-zero CumulativeUsage — a
// fresh session or a meta written before WS2 — must map to a nil
// *appwire.EvenerUsage so the usage cluster hides rather than rendering ↑0 ↓0.
func TestEvenerUsageFromCumulative(t *testing.T) {
	if got := evenerUsageFromCumulative(schema.CumulativeUsage{}); got != nil {
		t.Fatalf("evenerUsageFromCumulative(zero) = %+v, want nil", got)
	}

	got := evenerUsageFromCumulative(schema.CumulativeUsage{
		InputTokens:     100,
		OutputTokens:    50,
		CacheReadTokens: 10,
		TotalTokens:     150,
	})
	want := &appwire.EvenerUsage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 10, TotalTokens: 150}
	if got == nil || *got != *want {
		t.Fatalf("evenerUsageFromCumulative = %+v, want %+v", got, want)
	}
}

func TestPastEntryThread_CarriesWorkMetrics(t *testing.T) {
	sessionID := hubtest.SessionID(t)
	entry := pastEntryWithMeta(t, schema.SessionMeta{
		ID:         sessionID,
		WorkMillis: 5000,
		CumulativeUsage: schema.CumulativeUsage{
			InputTokens:  100,
			OutputTokens: 50,
			TotalTokens:  150,
		},
	})

	thread := requirePastEntryThread(t, hubcore.WebConfig{}, entry, false)

	if thread.Evener.WorkMillis != 5000 {
		t.Fatalf("thread.Evener.WorkMillis = %d, want 5000", thread.Evener.WorkMillis)
	}
	if thread.Evener.Usage == nil {
		t.Fatalf("thread.Evener.Usage = nil, want non-nil")
	}
	if thread.Evener.Usage.InputTokens != 100 || thread.Evener.Usage.OutputTokens != 50 || thread.Evener.Usage.TotalTokens != 150 {
		t.Fatalf("thread.Evener.Usage = %+v, want InputTokens=100 OutputTokens=50 TotalTokens=150", thread.Evener.Usage)
	}
	if thread.Evener.ActiveTurnStartedAt != 0 {
		t.Fatalf("thread.Evener.ActiveTurnStartedAt = %d, want 0 (ended session)", thread.Evener.ActiveTurnStartedAt)
	}
}

// TestPastEntryThread_CarriesCostTotal proves the past-entry hydrate stamps
// the session-level dollar total on EvenerThread from the cumulative usage at
// the cost the session's own ProfileID/Model resolve to on the hub's registry
// (spec §7.5) — the honest full-session figure, never a page of loaded turns
// — and honestly omits it when there is no usage, no registry, or no cost on
// the row (the absent-vs-zero distinction).
func TestPastEntryThread_CarriesCostTotal(t *testing.T) {
	cfg := hubcore.WebConfig{Registry: pricingRegistry(t)}
	usage := schema.CumulativeUsage{InputTokens: 100_000, OutputTokens: 20_000, TotalTokens: 120_000}

	pricedID := hubtest.SessionID(t)
	priced := pastEntryWithMeta(t, schema.SessionMeta{ID: pricedID, ProfileID: "anthropic", Model: "claude-opus-4-5", CumulativeUsage: usage})
	thread := requirePastEntryThread(t, cfg, priced, false)
	want := appwire.EstimateCost(costFor(cfg.Registry, "anthropic", "claude-opus-4-5"), thread.Evener.Usage)
	if want == "" {
		t.Fatal("fixture registry has no cost for anthropic/claude-opus-4-5")
	}
	if thread.Evener.Cost != want {
		t.Fatalf("thread.Evener.Cost = %q, want %q", thread.Evener.Cost, want)
	}
	if !strings.HasPrefix(thread.Evener.Cost, "~$") {
		t.Fatalf("thread.Evener.Cost = %q, want ~$ prefix", thread.Evener.Cost)
	}

	noUsageID := hubtest.SessionID(t)
	noUsage := pastEntryWithMeta(t, schema.SessionMeta{ID: noUsageID, ProfileID: "anthropic", Model: "claude-opus-4-5"})
	if got := requirePastEntryThread(t, cfg, noUsage, false); got.Evener.Cost != "" {
		t.Fatalf("no-usage thread.Evener.Cost = %q, want \"\" (absent)", got.Evener.Cost)
	}

	unknownInstanceID := hubtest.SessionID(t)
	unknownInstance := pastEntryWithMeta(t, schema.SessionMeta{ID: unknownInstanceID, ProfileID: "no-such-instance", Model: "claude-opus-4-5", CumulativeUsage: usage})
	if got := requirePastEntryThread(t, cfg, unknownInstance, false); got.Evener.Cost != "" {
		t.Fatalf("unresolvable-reference thread.Evener.Cost = %q, want \"\" (absent, not ~$0.00)", got.Evener.Cost)
	}

	// Flag day (spec §14.1): a hub with no registry has nothing to price
	// against and says so, rather than reaching for a bundled catalog.
	if got := requirePastEntryThread(t, hubcore.WebConfig{}, priced, false); got.Evener.Cost != "" {
		t.Fatalf("no-registry thread.Evener.Cost = %q, want \"\" (absent)", got.Evener.Cost)
	}
}

// TestPastEntryThread_UnnamedSessionKeepsTheShortForm proves the wire Name
// field agrees with the rail row (kata kspb / hubcore.nodeTitle) rather than
// the bare 22-char ID SessionDisplayName falls back to when a session has
// neither a generated name nor a prompt. Name feeds the pane header
// (model.name || ref) and the browser tab title (threadName(ref) ?? ref) on
// the frontend, and the TUI's tree title (thread.Name) directly — all three
// showed the raw ID until this fix (kata b309); the rail alone was fixed by
// kspb, in a different function (nodeTitle) that never touches this wire
// object.
//
// The short-circuit is scoped to Name only, not Preview: Preview is this
// wire object's own full-text field (unaffected, still the raw-ID fallback,
// matching the live-thread path in server/appwire_thread_projection.go and the TUI's own
// Name-then-Preview-then-SessionID chain), and SessionDisplayName itself
// stays untouched because eight other callers want its bare-ID last resort
// (see nodeTitle's doc comment).
func TestPastEntryThread_UnnamedSessionKeepsTheShortForm(t *testing.T) {
	const id = "033vq9Kif27AzZgnbjr55t" // a real 22-char UUIDv7 base62 payload

	unnamed := pastEntryWithMeta(t, schema.SessionMeta{ID: id})
	thread := requirePastEntryThread(t, hubcore.WebConfig{}, unnamed, false)
	if want := hubcore.ShortID(id); thread.Name != want {
		t.Fatalf("thread.Name = %q, want %q", thread.Name, want)
	}
	if thread.Name == id {
		t.Fatalf("thread.Name = %q — the raw payload, which is what ShortID exists to avoid", thread.Name)
	}
	if thread.Preview != id {
		t.Fatalf("thread.Preview = %q, want the raw ID %q (Preview keeps the full-text fallback)", thread.Preview, id)
	}

	// A prompted-but-unnamed session has something better than the ID to
	// show, so it keeps the prompt verbatim rather than being shortened.
	prompted := pastEntryWithMeta(t, schema.SessionMeta{ID: id, OriginalPrompt: "fix the login bug"})
	if got := requirePastEntryThread(t, hubcore.WebConfig{}, prompted, false).Name; got != "fix the login bug" {
		t.Fatalf("thread.Name (prompted) = %q, want the prompt verbatim", got)
	}

	// A named session is untouched.
	named := pastEntryWithMeta(t, schema.SessionMeta{ID: id, Name: "Login bug fix"})
	if got := requirePastEntryThread(t, hubcore.WebConfig{}, named, false).Name; got != "Login bug fix" {
		t.Fatalf("thread.Name (named) = %q, want %q", got, "Login bug fix")
	}
}

func runningSubagentProjectionConfig(t *testing.T) (hubcore.WebConfig, string) {
	t.Helper()
	return runningSubagentProjectionConfigWithState(t, "")
}

// childState, when non-empty, is the status the parent's daemon carries for
// the child ("" models an old daemon that carries no per-descendant states).
func runningSubagentProjectionConfigWithState(t *testing.T, childState string) (hubcore.WebConfig, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-running-subagent-0000000000")
	now := time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC)
	parentID := "02wMz5Txv1C3Hut0M8GCeB"
	childID := "02wMz5Txv2enqVTitaig6F"
	for _, meta := range []schema.SessionMeta{
		{ID: parentID, CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: childID, CreatedAt: now, UpdatedAt: now, ParentSessionID: parentID, IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	} {
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	var states map[string]string
	if childState != "" {
		states = map[string]string{childID: childState}
	}
	roster := hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:                 rendezvous.Entry{PID: 1, SessionID: parentID},
		SessionID:             parentID,
		Status:                appwire.ThreadStatusIdle,
		RunningSubagentIDs:    []string{childID},
		RunningSubagentStates: states,
	})
	return hubcore.WebConfig{Past: past, Roster: roster}, childID
}

func TestPastThreadReadProjectsRunningSubagentActive(t *testing.T) {
	cfg, childID := runningSubagentProjectionConfig(t)
	thread, ok := requirePastThreadForRead(t, cfg, appwire.ThreadReadParams{Ref: "local:" + childID})
	if !ok {
		t.Fatal("running subagent not found in past index")
	}
	if thread.Evener.MutationStateAuthoritative {
		t.Fatal("saved delegate data cannot prove mutation absence")
	}
	if thread.Status.Type != appwire.ThreadStatusActive {
		t.Fatalf("running subagent status = %q, want %q", thread.Status.Type, appwire.ThreadStatusActive)
	}
}

// A live (non-closed, resumable) in-process subagent whose daemon reports it
// settled must read as idle, not working: liveness is not activity.
func TestPastThreadReadProjectsIdleSubagentIdle(t *testing.T) {
	cfg, childID := runningSubagentProjectionConfigWithState(t, appwire.ThreadStatusIdle)
	thread, ok := requirePastThreadForRead(t, cfg, appwire.ThreadReadParams{Ref: "local:" + childID})
	if !ok {
		t.Fatal("idle subagent not found in past index")
	}
	if thread.Status.Type != appwire.ThreadStatusIdle {
		t.Fatalf("idle subagent status = %q, want %q", thread.Status.Type, appwire.ThreadStatusIdle)
	}
}

// indexPastTranscriptForTest builds the past session's first transcript-index
// sidecar, the way any read built one inline before the off-path repair took
// over (#4343): a test that asserts on a session's content, not on the first
// index of it, reads through the refusing path, which answers a never-indexed
// session with the retryable rebuilding state instead of data. Only a sidecar
// that does not exist yet is built — one a test deliberately staled or
// corrupted stays exactly as the test set it up, and a transcript no reader
// can index stays unindexed, its first-read behavior being that test's own
// subject.
func indexPastTranscriptForTest(t testing.TB, stateDir, sessionID string) {
	t.Helper()
	path := filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl")
	if _, err := os.Stat(path); err != nil {
		return
	}
	if _, err := os.Stat(filepath.Join(transcriptindex.DirFor(path), "CURRENT")); err == nil {
		return
	}
	index, err := transcriptindex.Open(path, transcriptindex.DirFor(path))
	if err != nil {
		return // a transcript no reader can index: the read answers for it
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
}

func seedBoundedPastThread(t *testing.T) (hubcore.WebConfig, appwire.ThreadReadParams) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-bounded-0000000000")
	sessionID := "02wMz5Txv47YP64RR3B9YJ"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: sessionID, ProfileID: "openai", Model: "gpt-5", TurnCount: 200,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
		SessionID: sessionID, CreatedAt: now, ProfileID: "openai", Model: "gpt-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Input fixture, not a durability test: batch the writes so seeding the
	// 200-turn transcript does not pay one fsync per Append. Close still
	// flushes, so the transcript read back is byte-identical.
	w.SyncInterval = time.Hour
	for range 199 {
		// One logical turn per exchange: user input opens, assistant reply
		// continues. Bare assistant runs would merge into one logical turn.
		if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("in")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("saved turn")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("capture")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'p', 'a', 'y'}
	if _, err := w.Record(schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call_img", Name: "screenshot", Content: "captured", ImageData: png, ImageMediaType: "image/png"},
	}}}}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	indexPastTranscriptForTest(t, stateDir, sessionID)
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	return hubcore.WebConfig{Past: idx}, appwire.ThreadReadParams{Ref: "local:" + sessionID, IncludeTurns: true, ItemLimit: 40}
}

// TestPastEntryThreadAdvertisesResumableCapabilities asserts a past/exited
// local thread advertises exactly the capabilities that actually succeed once
// qp94's auto-resume is in place (kata xr4x). The resume-and-retry mutations
// (compact, clear, change model, shutdown, send and queue) plus the
// always-available ones (fork, goal, rename, skill input) are true: a resumed
// daemon runs current code and consumes skill selections, re-verified per
// mutation against the live daemon. Steer and interrupt are false because the
// hub cannot carry them out for a thread with no daemon: they act on a turn
// that is already running, a cold session has none, and resuming one would
// give the control nothing to act on.
func TestPastEntryThreadAdvertisesResumableCapabilities(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-repo-0000000000")
	sessionID := "02wMz5Txv5aIxgf9yVdd0N"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		CreatedAt: now,
		UpdatedAt: now,
		TurnCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	entry, ok := idx.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	thread := requirePastEntryThread(t, hubcore.WebConfig{Past: idx}, entry, false)
	caps := thread.Evener.Capabilities

	want := appwire.ThreadCapabilities{
		Send:              true,
		ForkFromTurn:      true,
		Compact:           true,
		Clear:             true,
		ChangeModel:       true,
		ChangeVisionModel: true,
		Shutdown:          true,
		Goal:              true,
		SharedNotes:       true,
		Rename:            true,
		SkillInput:        true,
		CommandInput:      true,
		FileInput:         true,
		Queue:             true,
		// The hub pages the saved transcript from a before position itself.
		PageBefore: true,
		// Steer and Interrupt stay false: they act on a turn that is already
		// running, which a cold exited session does not have. Queue does not need
		// one — the hub resumes for it and the queued message runs as the next
		// turn (cmd/evener-hub/e2e_queue_prompt_exited_test.go drives that against
		// a real hub and daemon).
	}
	if caps != want {
		t.Fatalf("past thread capabilities:\n got  %+v\n want %+v", caps, want)
	}
}

func TestMergePastThreadForReadDoesNotReadSavedTurnsWhenLiveWindowPresent(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		t.Fatal("past thread not found")
	}
	path := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")
	if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	liveTurns := []appwire.Turn{{ID: "turn_live", ItemsView: "full"}}

	got, err := mergePastThreadForRead(context.Background(), cfg, params, appwire.Thread{
		ID:        entry.Row().ID,
		SessionID: entry.Row().ID,
		Turns:     liveTurns,
	}, false)
	if err != nil {
		t.Fatalf("merge live window with unreadable saved transcript: %v", err)
	}
	if !reflect.DeepEqual(got.Turns, liveTurns) {
		t.Fatalf("merged turns = %+v, want live window %+v", got.Turns, liveTurns)
	}
	if got.ModelProvider != entry.Row().Model || got.CWD != entry.Row().WorkingDir {
		t.Fatalf("merged metadata = model %q cwd %q, want %q %q", got.ModelProvider, got.CWD, entry.Row().Model, entry.Row().WorkingDir)
	}
}

func TestMergePastThreadForReadUsesSavedTurnsWhenLiveResponseHasNone(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		t.Fatal("past thread not found")
	}

	got, err := mergePastThreadForRead(context.Background(), cfg, params, appwire.Thread{ID: entry.Row().ID, SessionID: entry.Row().ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Turns) != entry.Row().TurnCount {
		t.Fatalf("merged turns = %d, want saved fallback %d", len(got.Turns), entry.Row().TurnCount)
	}
}

func TestPastThreadReadUsesBoundedSavedTranscript(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	full, ok := requirePastThreadForRead(t, cfg, params)
	if !ok || len(full.Turns) != 200 {
		t.Fatalf("full saved thread found=%v turns=%d, want true/200", ok, len(full.Turns))
	}
	forbidWholeTranscriptProjection(t)
	got, ok := requirePastThreadReadResponse(t, cfg, params)
	if !ok {
		t.Fatal("past thread not found")
	}
	if items := flattenTestItems(got.Thread.Turns); len(items) == 0 || len(items) > appwire.TranscriptItemPageLimit || got.OlderCursor == "" {
		t.Fatalf("bounded saved read = %d items, cursor %q; want 1..%d items and continuation", len(items), got.OlderCursor, appwire.TranscriptItemPageLimit)
	}
	// The newest logical turn is the user input plus its tool result; the
	// command-execution item with the embedded image is the second item.
	last := got.Thread.Turns[len(got.Thread.Turns)-1]
	found := false
	for _, item := range last.Items {
		if len(item.OutputImages) == 1 && item.OutputImages[0].Name == "screenshot" {
			found = true
		}
	}
	if !found {
		t.Fatalf("bounded saved projection lost embedded output image: %+v", last.Items)
	}
}

func TestPastThreadTranscriptReadersPropagateUnsupportedFormat(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		t.Fatal("past thread not found")
	}
	path := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")
	if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A transcript whose header no reader accepts can never be indexed, so
	// the read can neither repair it nor pretend the session has no history:
	// both surfaces answer the terminal history-failed error directly — the
	// header gate in answerPastTranscriptIndexError, which names entry 0,
	// a transcript that can never be indexed having no recorded entry to
	// name. The daemonless read identity is stamped at the wire layer, above
	// this raw call, so the plain error shape is what this layer answers.
	resp, found, err := pastThreadReadResponse(context.Background(), cfg, params)
	if !found {
		t.Fatal("past thread not found")
	}
	requireTranscriptHistoryFailedWithoutIdentity(t, err, 0)
	if resp.Thread.Turns != nil {
		t.Fatalf("past thread/read turns = %+v, want none", resp.Thread.Turns)
	}
	page, found, err := pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 1})
	if !found {
		t.Fatal("past thread not found")
	}
	requireTranscriptHistoryFailedWithoutIdentity(t, err, 0)
	if page.Data != nil {
		t.Fatalf("past thread/turns/list data = %+v, want none", page.Data)
	}
}

// TestPastThreadForRead_PastGateMisses pins every way the past gate declines
// a read: a hub with no past index, params naming no thread at all, a ref
// belonging to another source, and a thread id the index does not hold. All
// four must report "no past thread" with an empty thread and no error, since
// the callers (thread/read, thread/turns/list, the live-thread merge) treat
// found=false as "nothing to add" and an error as a failed read.
//
// The foreign-ref case seeds the index with a session whose id IS the remote
// ref's thread id: dropping the local-source check would answer another
// source's caller out of local session state.
func TestPastThreadForRead_PastGateMisses(t *testing.T) {
	cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
	emptyIndex := newRebuiltPastIndex(t, filepath.Join(t.TempDir(), "projects", "*"))

	for _, tc := range []struct {
		name   string
		cfg    hubcore.WebConfig
		params appwire.ThreadReadParams
	}{
		{"no past index", hubcore.WebConfig{}, appwire.ThreadReadParams{ThreadID: sessionID}},
		{"no ref and no thread id", cfg, appwire.ThreadReadParams{}},
		{"another source's ref", cfg, appwire.ThreadReadParams{Ref: "remote:" + sessionID}},
		{"thread id absent from the index", hubcore.WebConfig{Past: emptyIndex}, appwire.ThreadReadParams{ThreadID: sessionID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			thread, found, err := pastThreadForRead(context.Background(), tc.cfg, tc.params)
			if found || err != nil || !reflect.DeepEqual(thread, appwire.Thread{}) {
				t.Fatalf("pastThreadForRead = (%+v, %v, %v), want the empty not-found miss", thread, found, err)
			}
		})
	}
}

func TestPastThreadTurnsListUsesBoundedSavedTranscript(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	forbidWholeTranscriptProjection(t)
	first, ok := requirePastThreadReadResponse(t, cfg, params)
	if !ok || first.OlderCursor == "" {
		t.Fatal("past thread initial item page missing continuation")
	}
	got, ok := requirePastThreadTurnsList(t, cfg, appwire.ThreadTurnsListParams{Ref: params.Ref, Cursor: first.OlderCursor, ItemLimit: 30})
	if !ok {
		t.Fatal("past thread not found")
	}
	if items := flattenTestItems(got.Data); len(items) == 0 || len(items) > 30 {
		t.Fatalf("bounded saved page = %d items, want 1..30", len(items))
	}
}

// forbidWholeTranscriptProjection fails the test if anything projects a saved
// session's whole transcript into turns: a bounded read pages the index.
func forbidWholeTranscriptProjection(t *testing.T) {
	t.Helper()
	projection := pastEntryTurns
	pastEntryTurns = func(hubcore.WebConfig, hubcore.PastEntry) ([]appwire.Turn, error) {
		t.Fatal("a bounded read projected the whole saved transcript")
		return nil, nil
	}
	t.Cleanup(func() { pastEntryTurns = projection })
}

func TestPastThreadItemReadPropagatesContextCancellation(t *testing.T) {
	cfg, sessionID, _, _ := seedPastSessionWithActivity(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, found, err := pastThreadReadResponse(ctx, cfg, appwire.ThreadReadParams{
		Ref:          "local:" + sessionID,
		IncludeTurns: true,
		ItemLimit:    1,
	})
	if !found {
		t.Fatal("past item read did not find seeded session")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("past item read error = %v, want context.Canceled", err)
	}
}

func TestPastThreadItemBackfillHonorsPreCanceledContext(t *testing.T) {
	cfg, entry := seedPastItemPagingThread(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("initial", func(t *testing.T) {
		_, found, err := pastThreadItemReadResponse(ctx, cfg, appwire.ThreadReadParams{
			Ref:          "local:" + entry.Row().ID,
			IncludeTurns: true,
			ItemLimit:    40,
		})
		if !found {
			t.Fatal("past item read did not find seeded session")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("past item backfill error = %v, want context.Canceled", err)
		}
	})

	t.Run("continuation", func(t *testing.T) {
		latest, found, err := pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{
			Ref:       "local:" + entry.Row().ID,
			ItemLimit: 40,
		})
		if err != nil || !found {
			t.Fatalf("seed item page = (%v, %v, %v)", latest, found, err)
		}
		_, found, err = pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{
			Ref:       "local:" + entry.Row().ID,
			ItemLimit: 40,
			Cursor:    latest.NextCursor,
		})
		if !found {
			t.Fatal("past item continuation did not find seeded session")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("past item continuation error = %v, want context.Canceled", err)
		}
	})
}

func TestPastThreadItemPagingSplitsTurnsAndEntries(t *testing.T) {
	cfg, entry := seedPastItemPagingThread(t)
	params := appwire.ThreadReadParams{
		Ref:          "local:" + entry.Row().ID,
		IncludeTurns: true,
		ItemLimit:    40,
	}
	latest, found, err := pastThreadReadResponse(context.Background(), cfg, params)
	if err != nil || !found {
		t.Fatalf("past item read = (%+v, %v, %v)", latest, found, err)
	}
	if latest.OlderCursor == "" {
		t.Fatal("latest item page has no opaque older cursor")
	}
	// Each logical turn is a user input followed by its assistant burst, so
	// the fixture's 40- and 5-item bursts become 41- and 6-item turns; the
	// 40-item window splits turn one 6+34 and returns all six of turn two.
	if len(latest.Thread.Turns) != 2 || len(latest.Thread.Turns[0].Items) != 34 || len(latest.Thread.Turns[1].Items) != 6 {
		t.Fatalf("latest turn fragments = %+v, want 34 items and 6 items", latest.Thread.Turns)
	}
	if got := latest.Thread.Turns[0].Items[0].Text; got != "item-06" {
		t.Fatalf("latest first fragment item=%q, want item-06", got)
	}
	if got := latest.Thread.Turns[1].Items[0].Text; got != "in" {
		t.Fatalf("latest second fragment first item=%q, want the second turn's user input", got)
	}
	if got := latest.Thread.Turns[1].Items[1].Text; got != "item-40" {
		t.Fatalf("latest second fragment second item=%q, want item-40", got)
	}
	if !latest.Thread.Turns[0].HasEarlierItems || latest.Thread.Turns[0].HasLaterItems || latest.Thread.Turns[1].HasEarlierItems || latest.Thread.Turns[1].HasLaterItems {
		t.Fatalf("fragment completeness = first(%v,%v) second(%v,%v), want first earlier and no later on final", latest.Thread.Turns[0].HasEarlierItems, latest.Thread.Turns[0].HasLaterItems, latest.Thread.Turns[1].HasEarlierItems, latest.Thread.Turns[1].HasLaterItems)
	}

	older, found, err := pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{
		Ref:       params.Ref,
		ItemLimit: 40,
		Cursor:    latest.OlderCursor,
	})
	if err != nil || !found {
		t.Fatalf("past older item page = (%+v, %v, %v)", older, found, err)
	}
	if len(older.Data) != 1 || len(older.Data[0].Items) != 7 {
		t.Fatalf("older item page = %+v, want one seven-item fragment", older)
	}
	if got := older.Data[0].Items[0].Text; got != "in" {
		t.Fatalf("older first item=%q, want the first turn's user input", got)
	}
	if got := older.Data[0].Items[1].Text; got != "item-00" {
		t.Fatalf("older second item=%q, want item-00", got)
	}
	if older.Data[0].HasEarlierItems || !older.Data[0].HasLaterItems {
		t.Fatalf("older completeness=(%v,%v), want no earlier and later", older.Data[0].HasEarlierItems, older.Data[0].HasLaterItems)
	}
}

// TestPastThreadTurnsListPreservesDecoratedFragmentsWithoutTotals pins that a
// history page keeps every piece of its turn decoration — turn IDs, versions,
// transcript positions, per-turn usage and cost, and output-image URLs — while
// no longer deriving session totals it discards. It covers the latest page, an
// older cursor, an explicit Before boundary, a held snapshot, and a page read
// under a fork's divergence cut.
func TestPastThreadTurnsListPreservesDecoratedFragmentsWithoutTotals(t *testing.T) {
	cfg, entry, facts := seedDecoratedPagingThread(t)
	ctx := context.Background()
	ref := localAppRef(entry.Row().ID)

	// The snapshot and cursor expectations come from the fixture's own index,
	// read directly, not from another production response.
	window := indexLatestWindow(t, pastTranscriptPath(entry), 40)
	wantSnapshot := appwire.SnapshotIdentity{Incarnation: window.Incarnation, Length: window.Length}
	wantBefore := window.Candidates[0].Position
	cursorIdentity := appitempaging.CursorIdentity{
		ThreadRef:         localAppRef(entry.Row().ID),
		Incarnation:       window.Incarnation,
		ProjectionVersion: appitempaging.TranscriptItemProjectionVersion,
	}

	requireDecoratedLatestPage := func(page appwire.ThreadTurnsListResponse) {
		t.Helper()
		if len(page.Data) != 2 || len(page.Data[0].Items) != 34 || len(page.Data[1].Items) != 6 {
			t.Fatalf("latest fragments = %+v, want 34 and 6 items", page.Data)
		}
		alpha, beta := page.Data[0], page.Data[1]
		if alpha.ID != "turn_alpha" || beta.ID != "turn_beta" {
			t.Fatalf("fragment turn IDs = %q, %q, want turn_alpha, turn_beta", alpha.ID, beta.ID)
		}
		if alpha.Version != 43 || beta.Version != 50 {
			t.Fatalf("fragment versions = %d, %d, want 43, 50", alpha.Version, beta.Version)
		}
		if pos := alpha.Items[0].Position; pos == nil || *pos != (appwire.ThreadItemPosition{Entry: 8, Item: 0}) {
			t.Fatalf("latest first item position = %+v, want entry 8 item 0", pos)
		}
		if !alpha.HasEarlierItems || alpha.HasLaterItems || beta.HasEarlierItems || beta.HasLaterItems {
			t.Fatalf("latest completeness = alpha(%v,%v) beta(%v,%v), want alpha earlier only",
				alpha.HasEarlierItems, alpha.HasLaterItems, beta.HasEarlierItems, beta.HasLaterItems)
		}
		requireTurnUsageAndCost(t, alpha, facts.alphaUsage, facts.alphaCost)
		requireTurnUsageAndCost(t, beta, facts.betaUsage, facts.betaCost)
		last := alpha.Items[len(alpha.Items)-1]
		if last.Type != "commandExecution" {
			t.Fatalf("alpha's last item type = %q, want commandExecution", last.Type)
		}
		if len(last.OutputImages) != 1 || last.OutputImages[0].SHA != facts.imageSHA || last.OutputImages[0].URL != facts.imageURL {
			t.Fatalf("alpha output images = %+v, want sha %s served at %s", last.OutputImages, facts.imageSHA, facts.imageURL)
		}
	}

	latest, found, err := pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40})
	if err != nil || !found {
		t.Fatalf("latest turns/list = (%+v, %v, %v)", latest, found, err)
	}
	requireDecoratedLatestPage(latest)
	if latest.NextCursor == "" {
		t.Fatal("latest turns/list has no older cursor")
	}
	boundary, err := appitempaging.DecodeCursor(latest.NextCursor, cursorIdentity)
	if err != nil {
		t.Fatalf("decode latest cursor: %v", err)
	}
	if boundary != wantBefore {
		t.Fatalf("latest cursor boundary = %+v, want the fixture index's first position %+v", boundary, wantBefore)
	}

	requireOlderPage := func(page appwire.ThreadTurnsListResponse) {
		t.Helper()
		if len(page.Data) != 1 || len(page.Data[0].Items) != 7 {
			t.Fatalf("older fragments = %+v, want one 7-item fragment", page.Data)
		}
		alpha := page.Data[0]
		if alpha.ID != "turn_alpha" || alpha.Version != 43 {
			t.Fatalf("older fragment id/version = %q/%d, want turn_alpha/43", alpha.ID, alpha.Version)
		}
		if got := alpha.Items[0].Text; got != "in" {
			t.Fatalf("older first item = %q, want the turn's user input", got)
		}
		if got := alpha.Items[1].Text; got != "item-00" {
			t.Fatalf("older second item = %q, want item-00", got)
		}
		if alpha.HasEarlierItems || !alpha.HasLaterItems {
			t.Fatalf("older completeness = (%v,%v), want no earlier and later", alpha.HasEarlierItems, alpha.HasLaterItems)
		}
		if got := alpha.Items[0].Position; got == nil || *got != (appwire.ThreadItemPosition{Entry: 1, Item: 0}) {
			t.Fatalf("older first position = %+v, want entry 1 item 0", got)
		}
		if got := alpha.Items[1].Position; got == nil || *got != (appwire.ThreadItemPosition{Entry: 2, Item: 0}) {
			t.Fatalf("older second position = %+v, want entry 2 item 0", got)
		}
		if got := alpha.Items[len(alpha.Items)-1].Position; got == nil || *got != (appwire.ThreadItemPosition{Entry: 7, Item: 0}) {
			t.Fatalf("older last position = %+v, want entry 7 item 0", got)
		}
		requireTurnUsageAndCost(t, alpha, facts.alphaUsage, facts.alphaCost)
	}

	older, found, err := pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40, Cursor: latest.NextCursor})
	if err != nil || !found {
		t.Fatalf("older turns/list = (%+v, %v, %v)", older, found, err)
	}
	requireOlderPage(older)

	before, found, err := pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 40, Before: &wantBefore,
	})
	if err != nil || !found {
		t.Fatalf("before turns/list = (%+v, %v, %v)", before, found, err)
	}
	requireOlderPage(before)

	// The held-snapshot branch goes through thread/read, which still stamps
	// session totals; the page's fragment decoration must be identical.
	first, found, err := pastThreadReadResponse(ctx, cfg, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 40})
	if err != nil || !found {
		t.Fatalf("thread/read = (%+v, %v, %v)", first, found, err)
	}
	requireDecoratedLatestPage(appwire.ThreadTurnsListResponse{Data: first.Thread.Turns})
	if first.Snapshot == nil || *first.Snapshot != wantSnapshot {
		t.Fatalf("thread/read snapshot = %+v, want the fixture index's %+v", first.Snapshot, wantSnapshot)
	}
	held, found, err := pastThreadReadResponse(ctx, cfg, appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemLimit: 40, HeldSnapshot: &wantSnapshot,
	})
	if err != nil || !found {
		t.Fatalf("held-snapshot thread/read = (%+v, %v, %v)", held, found, err)
	}
	requireDecoratedLatestPage(appwire.ThreadTurnsListResponse{Data: held.Thread.Turns})
	if held.Snapshot == nil || *held.Snapshot != wantSnapshot {
		t.Fatalf("held-snapshot read snapshot = %+v, want the fixture index's %+v", held.Snapshot, wantSnapshot)
	}
	if held.Changes != nil && (len(held.Changes.Turns) != 0 || len(held.Changes.Items) != 0) {
		t.Fatalf("held-snapshot read changes = %+v, want no changed turns or items", held.Changes)
	}

	// A fork's divergence cut changes only the session totals the page does not
	// carry; the fragment decoration must survive it.
	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.DivergenceTurn = 3
		meta.ParentSessionID = "02wMz5Txv5aIxgf9yVdd0P"
	})
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	fork, found, err := pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40})
	if err != nil || !found {
		t.Fatalf("fork turns/list = (%+v, %v, %v)", fork, found, err)
	}
	requireDecoratedLatestPage(fork)
	requireTurnUsageAndCost(t, fork.Data[0], facts.alphaUsage, facts.alphaCost)
}

// requireTurnUsageAndCost fails unless turn carries the fixture's own per-turn
// usage and the cost its authored price facts produce.
func requireTurnUsageAndCost(t *testing.T, turn appwire.Turn, usage appwire.EvenerUsage, cost string) {
	t.Helper()
	if turn.Usage == nil || *turn.Usage != usage {
		t.Fatalf("turn %s usage = %+v, want %+v", turn.ID, turn.Usage, usage)
	}
	if turn.Cost != cost {
		t.Fatalf("turn %s cost = %q, want %q", turn.ID, turn.Cost, cost)
	}
}

// seedDecoratedPagingThread seeds the paging fixture as new-format completed
// turns carrying usage and an output image, so every decorated field the page
// must preserve is authored here rather than derived from a read.
func seedDecoratedPagingThread(t *testing.T) (hubcore.WebConfig, hubcore.PastEntry, decoratedPagingFacts) {
	t.Helper()
	alphaUsage := llm.Usage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100}
	betaUsage := llm.Usage{InputTokens: 4000, OutputTokens: 400, TotalTokens: 4400}
	imageData := []byte("decorated paging fixture output image")

	// One new-format entry contributes one item, so the 41-item turn and the
	// 6-item turn are authored as 39 and 5 text entries behind their user input.
	entries := []schema.Turn{
		execution("turn_alpha", schema.NewTurn(schema.TurnUserInput, llm.User("in"))),
	}
	for i := range 39 {
		turn := execution("turn_alpha", schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("item-%02d", i))))
		if i == 0 {
			turn.Usage = alphaUsage
		}
		entries = append(entries, turn)
	}
	entries = append(entries,
		execution("turn_alpha", schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
				Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID: "call_paging_image", Name: "shell", Arguments: json.RawMessage(`{"argv":["screenshot"]}`),
				},
			}}},
		}),
		execution("turn_alpha", schema.Turn{
			Kind: schema.TurnToolResults,
			Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
				Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call_paging_image", Name: "shell", Content: "captured",
					ImageData: imageData, ImageMediaType: "image/png",
				},
			}}},
		}),
		completedExecution("turn_alpha"),
		execution("turn_beta", schema.NewTurn(schema.TurnUserInput, llm.User("in"))),
	)
	for i := 40; i < 45; i++ {
		turn := execution("turn_beta", schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("item-%02d", i))))
		if i == 40 {
			turn.Usage = betaUsage
		}
		entries = append(entries, turn)
	}
	entries = append(entries, completedExecution("turn_beta"))
	cfg, entry, _ := seedIndexedPastSession(t, entries...)
	cfg.Registry = pricingRegistry(t)
	// The fixture records the model its cost is a fact of.
	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.ProfileID = "anthropic"
		meta.Model = "claude-opus-4-5"
	})
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	entry, ok := cfg.Past.Find(entry.Row().ID)
	if !ok {
		t.Fatal("decorated paging fixture disappeared from the past index")
	}
	sha := hex.EncodeToString(sha256Sum(imageData))
	return cfg, entry, decoratedPagingFacts{
		alphaUsage: appwire.EvenerUsage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
		betaUsage:  appwire.EvenerUsage{InputTokens: 4000, OutputTokens: 400, TotalTokens: 4400},
		// The curated anthropic/claude-opus-4-5 row prices input at $5/M and
		// output at $25/M: 1000*5+100*25 = $0.0075, 4000*5+400*25 = $0.03.
		alphaCost: "~$0.01",
		betaCost:  "~$0.03",
		imageSHA:  sha,
		imageURL:  "/s/" + entry.Row().ID + "/images/" + sha,
	}
}

// decoratedPagingFacts is what seedDecoratedPagingThread authored, so expected
// page fields come from the fixture rather than from a read.
type decoratedPagingFacts struct {
	alphaUsage appwire.EvenerUsage
	betaUsage  appwire.EvenerUsage
	alphaCost  string
	betaCost   string
	imageSHA   string
	imageURL   string
}

func sha256Sum(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

func seedPastItemPagingThread(t *testing.T) (hubcore.WebConfig, hubcore.PastEntry) {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	index, sessionID, _ := seedPastProjectState(t, "project-item-paging", "02wMz5Txv5aIxgf9yVdd0N", schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5", TurnCount: 2,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	}, func(stateDir, sessionID string) {
		writer, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
			SessionID: sessionID, CreatedAt: now, ProfileID: "openai", Model: "gpt-5",
		})
		if err != nil {
			t.Fatal(err)
		}
		writer.SyncInterval = time.Hour
		for turnIndex, count := range []int{40, 5} {
			parts := make([]llm.ContentPart, 0, count)
			for i := range count {
				parts = append(parts, llm.ContentPart{Kind: llm.ContentText, Text: fmt.Sprintf("item-%02d", turnIndex*40+i)})
			}
			// One logical turn per assistant burst: a user input opens each one.
			if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User("in")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Record(schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: parts}}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		indexPastTranscriptForTest(t, stateDir, sessionID)
	})
	entry, ok := index.Find(sessionID)
	if !ok {
		t.Fatal("past item-paging entry not found")
	}
	return hubcore.WebConfig{Past: index}, entry
}

func writeHistoricalJobLog(t *testing.T, path string, ts time.Time, jobID string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	startedAt := ts.Format(time.RFC3339Nano)
	endedAt := ts.Add(time.Second).Format(time.RFC3339Nano)
	lines := []string{
		`{"kind":"job_started","seq":1,"ts":"` + startedAt + `","job_id":"` + jobID + `","type":"delegate","task":"inspect billing","owner_session_id":"02wMz5Txv1C3Hut0M8GCeB","visible_to_session_id":"02wMz5Txv1C3Hut0M8GCeB","delegate_id":"dlg_A","origin_tool_call_id":"call_delegate","started_at":"` + startedAt + `"}`,
		`{"kind":"job_session_assigned","seq":2,"ts":"` + startedAt + `","job_id":"` + jobID + `","transcript_ref":"local:child"}`,
		`{"kind":"job_finished","seq":3,"ts":"` + endedAt + `","job_id":"` + jobID + `","status":"completed","reason":"exit_zero","ended_at":"` + endedAt + `","output_bytes":42}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestStampSessionImageURLsIsTheOnlyAuthorityForTheSHARoute pins the three
// rules the sha-addressed route depends on. Producers (the agent live, the
// transcript projector on reload) mint sha-only descriptors and never a URL;
// this is where the route is decided, once, for both.
func TestStampSessionImageURLsIsTheOnlyAuthorityForTheSHARoute(t *testing.T) {
	sha := strings.Repeat("a", 64)
	turns := []appwire.Turn{{Items: []appwire.ThreadItem{{OutputImages: []appwire.OutputImage{
		{Source: "tool-result", SHA: sha},
		{Source: "read-file", SHA: sha, URL: "/doc/image?session=s&path=shot.png"},
		{Source: "shell-path", Path: "shot.png"},
	}}}}}
	stampSessionImageURLs("proj/one", turns)
	got := turns[0].Items[0].OutputImages
	if got[0].URL != "/s/proj%2Fone/images/"+sha {
		t.Errorf("sha-only descriptor URL=%q, want the escaped sha route", got[0].URL)
	}
	if got[1].URL != "/doc/image?session=s&path=shot.png" {
		t.Errorf("already-routed descriptor URL=%q, want it left alone", got[1].URL)
	}
	if got[2].URL != "" {
		t.Errorf("sha-less descriptor URL=%q, want no route invented for it", got[2].URL)
	}
}

func TestStampSessionImageURLsLeavesDescriptorsAloneWithoutASession(t *testing.T) {
	sha := strings.Repeat("b", 64)
	turns := []appwire.Turn{{Items: []appwire.ThreadItem{{OutputImages: []appwire.OutputImage{{SHA: sha}}}}}}
	stampSessionImageURLs("", turns)
	if url := turns[0].Items[0].OutputImages[0].URL; url != "" {
		t.Fatalf("URL=%q, want no route stamped when the session is unknown", url)
	}
}

// TestStampSessionImageURLsCoversReplayedInputImages pins kata ck8z: a
// replayed user-attached image reaches the wire with only metadata sha/size
// (apptranscript.AddressedImageProjector strips the bytes), and handleSessionImage serves
// exactly that sha back — so the stamping pass must put the fetchable route
// on the item, not leave the client to reconstruct it from metadata.
func TestStampSessionImageURLsCoversReplayedInputImages(t *testing.T) {
	sha := strings.Repeat("d", 64)
	turns := []appwire.Turn{{Items: []appwire.ThreadItem{{Images: []appwire.InputItem{
		{Type: "image", Metadata: map[string]string{"sha": sha, "size": "78"}},
		{Type: "image", URL: "/doc/image?session=s&path=shot.png", Metadata: map[string]string{"sha": sha}},
		{Type: "image", Name: "inline.png"},
	}}}}}
	stampSessionImageURLs("proj/one", turns)
	got := turns[0].Items[0].Images
	if got[0].URL != "/s/proj%2Fone/images/"+sha {
		t.Errorf("sha-metadata image URL=%q, want the escaped sha route", got[0].URL)
	}
	if got[1].URL != "/doc/image?session=s&path=shot.png" {
		t.Errorf("already-routed image URL=%q, want it left alone", got[1].URL)
	}
	if got[2].URL != "" {
		t.Errorf("sha-less image URL=%q, want no route invented for it", got[2].URL)
	}
}

// TestStampThreadImageURLsFallsBackToThreadID mirrors how the file-backed
// enrichment resolves a thread's session: SessionID first, thread ID second.
func TestStampThreadImageURLsFallsBackToThreadID(t *testing.T) {
	sha := strings.Repeat("c", 64)
	thread := stampThreadImageURLs(appwire.Thread{
		ID:    "02wMz5Txv733WHFsVy66SR",
		Turns: []appwire.Turn{{Items: []appwire.ThreadItem{{OutputImages: []appwire.OutputImage{{SHA: sha}}}}}},
	})
	if url := thread.Turns[0].Items[0].OutputImages[0].URL; url != "/s/02wMz5Txv733WHFsVy66SR/images/"+sha {
		t.Fatalf("URL=%q, want the sha route built from the thread id", url)
	}
}

func TestPastThreadSkillPortableFilteredWithoutCWD(t *testing.T) {
	home, extra := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	writeSkillFixture(t, filepath.Join(home, ".agents", "skills"), "portable-cold", "PORTABLE_COLD_1")
	writeSkillFixture(t, extra, "configured-cold", "CONFIGURED_COLD_1")
	writeSkillFile(t, filepath.Join(extra, "hidden", "SKILL.md"), "---\nname: hidden\ndescription: fixture\nuser-invocable: false\n---\nHIDDEN_1\n")
	got := discoverPastThreadSkillsForEntry(t, pastEntryWithMeta(t, schema.SessionMeta{Config: schema.ConfigSnapshot{SkillsDirs: []string{extra}}}))
	if !hasSkill(got.Skills, "portable-cold") || !hasSkill(got.Skills, "configured-cold") || hasSkill(got.Skills, "hidden") {
		t.Fatalf("cold catalog=%+v", got)
	}
}

func isolateThreadSkillHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

// TestDiscoverPastThreadSkillsCarriesDiagnostics: the past-thread discovery
// view must surface the Stage 1 source-detail diagnostics (the fixture
// overrides the embedded doctoring-evener skill from two directories, which
// is a recorded collision) so thread/read can carry them on
// EvenerDiagnostics.SkillDiagnostics instead of discarding them.
func TestDiscoverPastThreadSkillsCarriesDiagnostics(t *testing.T) {
	_, entry := seedPastSessionWithSkillFixtures(t)
	catalog := discoverPastThreadSkillCatalog(pastThreadMeta(t, entry))
	if len(catalog.Skills) == 0 {
		t.Fatal("expected the fixture's user-advertised skills")
	}
	found := false
	for _, d := range catalog.Diagnostics {
		if d.Category == "collision" && d.Name == "doctoring-evener" {
			found = true
		}
	}
	if !found {
		t.Fatalf("discovery diagnostics missing the doctoring-evener collision: %+v", catalog.Diagnostics)
	}

	thread := attachPastThreadSkillCatalog(pastThreadMeta(t, entry), appwire.Thread{ID: entry.Row().ID})
	if thread.Evener.Diagnostics == nil || len(thread.Evener.Diagnostics.SkillDiagnostics) == 0 {
		t.Fatalf("attach dropped the discovery diagnostics: %+v", thread.Evener.Diagnostics)
	}
}

// TestDiscoverPastThreadSkillsCarriesPluginDiagnostics: plugin.SkillSources
// returns its own manifest-selection diagnostics (a duplicate manifest name is
// a collision; a directory without a readable manifest is an unreadable
// source). The past-thread discovery view must preserve them alongside the
// catalog diagnostics, or thread/read silently omits plugin collisions and
// unreadable manifests from EvenerDiagnostics.SkillDiagnostics.
func TestDiscoverPastThreadSkillsCarriesPluginDiagnostics(t *testing.T) {
	isolateThreadSkillHome(t)
	root := t.TempDir()
	first := writeThreadSkillPlugin(t, root, "dup-plugin", "plugin-skill", "first")
	second := writeThreadSkillPlugin(t, root, "dup-plugin", "plugin-skill", "second")
	missing := filepath.Join(root, "absent-plugin")
	entry := pastEntryWithMeta(t, schema.SessionMeta{Config: schema.ConfigSnapshot{PluginDirs: []string{first, second, missing}}})
	catalog := discoverPastThreadSkillCatalog(pastThreadMeta(t, entry))

	var collision, unreadable bool
	for _, d := range catalog.Diagnostics {
		if d.Category == "collision" && d.Name == "dup-plugin" {
			collision = true
		}
		if d.Category == "unreadable_source" && d.Source == missing {
			unreadable = true
		}
	}
	if !collision {
		t.Fatalf("plugin collision diagnostic dropped: %+v", catalog.Diagnostics)
	}
	if !unreadable {
		t.Fatalf("plugin unreadable-source diagnostic dropped: %+v", catalog.Diagnostics)
	}
}

// TestThreadReadPastSessionSkipsFullTurnProjection pins the click path's cost
// contract: a thread/read for a past session (a local daemon that does not own
// the session answers empty) must serve turns from the windowed past item page
// WITHOUT computing the full-transcript turns projection first. The full
// projection costs O(transcript size) on every click and the handler discards
// its turns in favor of the windowed page, so asking for them at all is pure
// per-click waste on delegate-heavy or long sessions.
func TestThreadReadPastSessionSkipsFullTurnProjection(t *testing.T) {
	cfg, entry := seedPastItemPagingThread(t)
	ref := "local:" + entry.Row().ID

	// A local daemon that does not own the session answers with an empty
	// thread, exactly what the real daemon's snapshot does for a past session.
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{}, nil
	})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	defer upstream.Close()
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{
			SourceID: "local", ThreadID: entry.Row().ID, SessionID: entry.Row().ID,
			WorkspaceRef: ref, Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion,
		}}}
	}, http.DefaultClient)
	sources := appsource.NewRegistry()
	sources.Add(source)
	server := newHubAppServer(cfg, sources)

	projection := pastEntryTurns
	projected := 0
	pastEntryTurns = func(c hubcore.WebConfig, e hubcore.PastEntry) ([]appwire.Turn, error) {
		projected++
		return projection(c, e)
	}
	t.Cleanup(func() { pastEntryTurns = projection })

	wire := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer wire.Close()
	client := dialHubRPCInitialized(t, wire)
	read, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemsView: "full", ItemLimit: 40,
	})
	if err != nil {
		t.Fatalf("thread/read past session: %v", err)
	}

	// The windowed page still supplies the full click experience: the same
	// 34+6 item split pastThreadReadResponse produces, with the merged metadata.
	items := 0
	for _, turn := range read.Thread.Turns {
		items += len(turn.Items)
	}
	if items != 40 || len(read.Thread.Turns) != 2 {
		t.Fatalf("windowed turns = %d turns %d items, want 2 turns 40 items", len(read.Thread.Turns), items)
	}
	if read.OlderCursor == "" {
		t.Fatal("windowed response omitted the older cursor")
	}
	if read.Thread.SessionID != entry.Row().ID || read.Thread.CWD != "/tmp/project" {
		t.Fatalf("merged metadata missing: sessionID=%q cwd=%q", read.Thread.SessionID, read.Thread.CWD)
	}
	if projected != 0 {
		t.Fatalf("thread/read computed the full past-turn projection %d times, want 0: the windowed page supplies the turns, so the O(transcript) projection is per-click waste", projected)
	}
}

// TestPastEntryTurns_FlushesUnpairedCommunicate verifies that the full
// past-entry read (computePastEntryTurns) flushes unpaired communicates —
// a session whose last assistant turn issues a communicate call with no
// paired result turn must render the flushed agentMessage. Before the fix,
// computePastEntryTurns threaded the shared registry through
// pastTranscriptCache.ItemTurnsFromFile but never called
// FlushUnpairedCommunicates, so the trailing agentMessage was silently
// dropped on the full past-entry read (while the paged read flushed
// internally). This test proves the full read now agrees with the paged read.
func TestPastEntryTurns_FlushesUnpairedCommunicate(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-repo-0000000000")
	sessionID := "01UNPAIRED"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	w, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
		SessionID: sessionID,
		CreatedAt: now,
		ProfileID: "anthropic",
		Model:     "claude-opus-4-5",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Record(schema.Turn{
		Kind:    schema.TurnUserInput,
		Message: llm.User("do it"),
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record user: %v", err)
	}
	// Assistant turn with a valid-JSON communicate call and no paired result
	// turn — the unpaired shape the flush must handle.
	if _, err := w.Record(schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "thinking"},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				ID:        "call_unpaired_past",
				Name:      "communicate",
				Arguments: json.RawMessage(`{"content":"hello there"}`),
			}},
		}},
	}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record assistant: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	indexPastTranscriptForTest(t, stateDir, sessionID)

	entry := pastEntryWithDetail(t, stateDir, schema.SessionMeta{ID: sessionID, ProfileID: "anthropic", Model: "claude-opus-4-5"})
	cfg := hubcore.WebConfig{}

	// Full past-entry read must include the flushed agentMessage.
	turns := requirePastEntryTurns(t, cfg, entry)
	if len(turns) == 0 {
		t.Fatalf("past-entry read produced %d turns, want at least 1", len(turns))
	}
	var fullFlushed string
	for _, item := range turns[len(turns)-1].Items {
		if item.Type == "agentMessage" && item.Text == "hello there" {
			fullFlushed = item.Text
		}
	}
	if fullFlushed == "" {
		t.Fatalf("full past-entry read must flush the unpaired communicate agentMessage (Text %q not found); items: %+v", "hello there", turns[len(turns)-1].Items)
	}

	// Paged past-entry read already flushes internally (item-window path
	// flushes), so it must also include the flushed agentMessage — proving
	// full-read and paged-read parity.
	page, err := pastEntryLatestItems(context.Background(), entry, "", 40, nil, false, 0, "")
	if err != nil {
		t.Fatalf("pastEntryLatestItems: %v", err)
	}
	var pagedFlushed string
	for _, c := range page.Candidates {
		if c.Item.Type == "agentMessage" && c.Item.Text == "hello there" {
			pagedFlushed = c.Item.Text
		}
	}
	if pagedFlushed == "" {
		t.Fatalf("paged past-entry read must flush the unpaired communicate agentMessage; candidates: %+v", page.Candidates)
	}
	if fullFlushed != pagedFlushed {
		t.Errorf("full read flushed Text = %q, paged read flushed Text = %q, want equal", fullFlushed, pagedFlushed)
	}
}

// A saved transcript pages before a boundary with no cursor the same as with
// the cursor that points there.
func TestPastThreadTurnsListBeforeWithoutACursor(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	latest, found, err := pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 5})
	if !found || err != nil {
		t.Fatalf("latest saved page: found=%v err=%v", found, err)
	}
	items := flattenTestItems(latest.Data)
	if len(items) == 0 || items[0].Position == nil || latest.NextCursor == "" {
		t.Fatalf("latest saved page = %+v, want positioned items and a cursor", latest)
	}
	withCursor, _, err := pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 5, Cursor: latest.NextCursor})
	if err != nil {
		t.Fatalf("saved page with a cursor: %v", err)
	}
	cursorless, _, err := pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 5, Before: items[0].Position})
	if err != nil {
		t.Fatalf("saved page before the latest page's first item: %v", err)
	}
	ids := func(page appwire.ThreadTurnsListResponse) []string {
		var out []string
		for _, item := range flattenTestItems(page.Data) {
			out = append(out, item.ID)
		}
		return out
	}
	if got, want := ids(cursorless), ids(withCursor); len(want) == 0 || !slicesEqual(got, want) {
		t.Fatalf("cursorless saved page = %v, want the cursor's page %v", got, want)
	}
	future := &appwire.ThreadItemPosition{Entry: items[0].Position.Entry + 10_000}
	_, _, err = pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 5, Before: future})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("saved page before a future position: error = %T %v, want a stale cursor", err, err)
	}
	if data, ok := wireErr.Data.(appwire.ErrorData); !ok || data.EvenerErrorInfo != appwire.ErrorTranscriptItemCursorStale {
		t.Fatalf("saved page before a future position: error data = %#v, want stale cursor", wireErr.Data)
	}
}

func TestHubRPCInitialWindowListServesSavedSessions(t *testing.T) {
	cfg, readParams := seedBoundedPastThread(t)
	params := appwire.ThreadTurnsListParams{
		Ref:        readParams.Ref,
		ItemLimit:  readParams.ItemLimit,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 1},
	}
	server := newHubAppServer(cfg, appsource.NewRegistry())
	value, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadTurnsList, Params: mustPagingJSON(t, params),
	})
	if err != nil {
		t.Fatalf("saved initial window list: %v", err)
	}
	page, ok := value.(appwire.ThreadTurnsListResponse)
	if !ok {
		t.Fatalf("saved initial window list response = %T", value)
	}
	if page.Window == nil || page.Window.AppliedBy != transcriptWindowAppliedBySavedIndex {
		t.Fatalf("saved initial window list window = %+v, want the saved index", page.Window)
	}
	if len(page.Data) != 1 {
		t.Fatalf("saved initial window turns = %d, want the single requested turn", len(page.Data))
	}
}

// TestPastEntryTurns_KeepsRecordedRoundOnSettledCall pins the round on a
// settled command row of the hub's full saved-transcript read.
//
// It calls computePastEntryTurns itself because that is the read clients get:
// appItemsFromReplayTurn supplies apptranscript.ProjectTurn, which does not
// apply the identity read model, so the assistant tool row carries no RoundID
// while the transcript records one on the announcing entry. A standalone
// delivery between the call and its result makes executionItems settle the
// result into the announced row, and an empty round names no round to a client
// reconciling by round id.
//
// The fixture writes a real transcript through the real writer, so the round,
// turn and entry ordinals below are what the producer recorded.
func TestPastEntryTurns_KeepsRecordedRoundOnSettledCall(t *testing.T) {
	const (
		sessionID = "01ROUNDFALLBACK"
		turnID    = "t_round_fallback"
		callID    = "d1"
		shellOut  = "listing"
	)
	stateDir := filepath.Join(t.TempDir(), "projects", "project-repo-0000000000")
	transcriptPath := schema.SessionTranscriptPath(stateDir, sessionID)
	w, err := transcript.NewWriter(transcriptPath, transcript.Header{
		SessionID: sessionID,
		CreatedAt: time.Unix(1700000000, 0).UTC(),
		ProfileID: "anthropic",
		Model:     "claude-opus-4-5",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	record := func(turn schema.Turn, place transcript.Placement) transcript.Record {
		t.Helper()
		rec, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: place})
		if err != nil {
			t.Fatalf("record %s: %v", turn.Kind, err)
		}
		if !rec.Recorded {
			t.Fatalf("record %s: the writer recorded nothing", turn.Kind)
		}
		return rec
	}

	roundID := identifier.MustNewRoundID()
	w.BeginExecution(turnID, false)
	record(schema.NewTurn(schema.TurnUserInput, llm.User("deliver")), transcript.PlaceSession)
	opener := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: callID, Name: "shell", Arguments: []byte(`{"cmd":"ls"}`)}},
	}})
	opener.RoundID = roundID
	openerRecord := record(opener, transcript.PlaceSession)
	// A standalone delivery inside the execution, then the call's answer.
	record(schema.NewTurn(schema.TurnSteering, llm.User("a delivered note")), transcript.PlaceDelivery)
	resultRecord := record(schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "shell", Content: shellOut}},
	}}}, transcript.PlaceSession)
	record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after the delivery")), transcript.PlaceSession)
	record(schema.Turn{Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}}, transcript.PlaceCompletion)
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Independent fixture evidence: the file records the round on the announcing
	// entry, and none on the answering one. Both are read back from the bytes,
	// not from the writer's returns.
	f, err := os.Open(transcriptPath)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	defer f.Close() //nolint:errcheck // a read-only walk
	var openerStored, resultStored schema.Turn
	ordinal := 0
	if _, err := transcript.Scan(t.Context(), f, transcript.DefaultMaxLineBytes, func(_ []byte, rec transcript.Entry) error {
		ordinal++
		switch ordinal {
		case int(openerRecord.Ordinal) + 1:
			openerStored = rec.Turn
		case int(resultRecord.Ordinal) + 1:
			resultStored = rec.Turn
		}
		return nil
	}); err != nil {
		t.Fatalf("scan transcript: %v", err)
	}
	if openerStored.Format != schema.TurnFormatIdentity || openerStored.TurnID != turnID {
		t.Fatalf("announcing entry stamps = format %d turn %q, want the identity format under %q", openerStored.Format, openerStored.TurnID, turnID)
	}
	if openerStored.RoundID != roundID {
		t.Fatalf("announcing entry round = %q, want the recorded %q: the row's round must come from this entry", openerStored.RoundID, roundID)
	}
	if resultStored.RoundID != "" {
		t.Fatalf("answering entry round = %q, want none: only the announcing entry records one", resultStored.RoundID)
	}

	entry := pastEntryWithDetail(t, stateDir, schema.SessionMeta{ID: sessionID, ProfileID: "anthropic", Model: "claude-opus-4-5"})
	// The hub's own full saved-transcript projector, selected by the production
	// call itself: no projector and no pastEntryTurns replacement here.
	turns, err := computePastEntryTurns(hubcore.WebConfig{}, entry)
	if err != nil {
		t.Fatalf("computePastEntryTurns: %v", err)
	}

	// The projector mints a call item from the entry's 1-based index and the
	// content part, so one part at part 0 gives this id.
	wantID := fmt.Sprintf("item_tool_%d_0", int(openerRecord.Ordinal)+1)
	var shell appwire.ThreadItem
	shellAt, deliveryAt, rows := -1, -1, 0
	for i, item := range flattenTestItems(turns) {
		switch {
		case item.Type == "commandExecution" && item.CallID == callID:
			rows++
			shell, shellAt = item, i
		case item.Type == "steering":
			deliveryAt = i
		}
	}
	if rows != 1 {
		t.Fatalf("call %s kept %d command rows, want 1: the result settles the row its own entry announced", callID, rows)
	}
	if deliveryAt < 0 {
		t.Fatalf("no steering row for the fixture's delivery")
	}
	if shellAt >= deliveryAt {
		t.Errorf("settled row at item %d is not before the delivery at item %d, want the announcing entry's position", shellAt, deliveryAt)
	}
	if shell.ID != wantID {
		t.Errorf("settled row id = %q, want %q, the id the announcing entry mints", shell.ID, wantID)
	}
	if shell.TurnID != turnID {
		t.Errorf("settled row turn = %q, want %q", shell.TurnID, turnID)
	}
	if shell.RoundID != roundID {
		t.Errorf("settled row round = %q, want the announcing entry's %q: the hub's full saved read dropped the round", shell.RoundID, roundID)
	}
	if shell.Status != appwire.TurnStatusCompleted {
		t.Errorf("settled row status = %q, want completed", shell.Status)
	}
	if shell.Output != shellOut {
		t.Errorf("settled row output = %q, want the result's payload %q", shell.Output, shellOut)
	}
}

// #6819: the whole-file replay and the index must list the same items for one
// entry sequence — a command result with an explicit call id, then the
// communicate delivery that answers the communicate call announced beside it.
// The replay projects under the read model's entry rules, so the delivery
// renders in the turn it names, at its own entry, like the index's item,
// instead of being flushed into whatever turn comes last.
func TestPastEntryTurnsRendersACommunicateDeliveryLikeTheIndex(t *testing.T) {
	cases := map[string]struct {
		assistantText string
		message       string
		wantMessage   bool
	}{
		"delivered": {assistantText: "working", message: "hi", wantMessage: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "projects", "project-repo-0000000000")
			sessionID := "02wMz5Txv5aIxgf9yVdd0N"
			if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1700000000, 0).UTC()
			if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
				ID:        sessionID,
				ProfileID: "openai",
				Model:     "gpt-5",
				EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
				CreatedAt: now,
				UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl")
			w, err := transcript.NewWriter(path, transcript.Header{
				SessionID: sessionID,
				CreatedAt: now,
				ProfileID: "openai",
				Model:     "gpt-5",
			})
			if err != nil {
				t.Fatalf("NewWriter: %v", err)
			}
			identity := func(turnID string, turn schema.Turn) schema.Turn {
				turn.Format, turn.TurnID = schema.TurnFormatIdentity, turnID
				return turn
			}
			opener := identity("turn_6819", schema.NewTurn(schema.TurnUserInput, llm.User("start")))
			opener.TurnKind = schema.TurnSpanExecution
			delivery := identity("turn_6819", schema.NewTurn(schema.TurnCommunicate, llm.User("")))
			delivery.Communicate = &schema.CommunicateInfo{CallID: "com1", Message: tc.message, EndTurn: true}
			next := identity("turn_after", schema.NewTurn(schema.TurnUserInput, llm.User("next")))
			next.TurnKind = schema.TurnSpanExecution
			entries := []schema.Turn{
				opener,
				identity("turn_6819", schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: tc.assistantText},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "cmd1", Name: "read_file", Arguments: json.RawMessage(`{}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "com1", Name: "communicate", Arguments: mustJSON(map[string]string{"content": tc.message})}},
				}}}),
				identity("turn_6819", schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "cmd1", Name: "read_file", Content: "ok"}},
				}}}),
				delivery,
				next,
			}
			for _, entry := range entries {
				if _, err := w.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
					t.Fatalf("Record: %v", err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
			pastEntry, ok := idx.Find(sessionID)
			if !ok {
				t.Fatal("past entry not found")
			}
			index, err := transcriptindex.Open(path, transcriptindex.DirFor(path))
			if err != nil {
				t.Fatalf("index open: %v", err)
			}
			t.Cleanup(func() { _ = index.Close() })
			window, err := index.Latest(appwire.TranscriptItemPageLimit)
			if err != nil {
				t.Fatalf("index Latest: %v", err)
			}
			describe := func(turnID, itemType, callID, status, text string) string {
				return turnID + "|" + itemType + "|" + callID + "|" + status + "|" + text
			}
			var indexed []string
			for _, candidate := range window.Candidates {
				indexed = append(indexed, describe(candidate.TurnID, candidate.Item.Type, candidate.Item.CallID, candidate.Item.Status, candidate.Item.Text))
			}
			var replayed []string
			for _, turn := range requirePastEntryTurns(t, hubcore.WebConfig{Past: idx}, pastEntry) {
				for _, item := range turn.Items {
					replayed = append(replayed, describe(turn.ID, item.Type, item.CallID, item.Status, item.Text))
				}
			}
			if !reflect.DeepEqual(replayed, indexed) {
				t.Fatalf("replay items = %v, indexed = %v", replayed, indexed)
			}
			want := describe("turn_6819", "agentMessage", "com1", "completed", tc.message)
			found := false
			for _, got := range indexed {
				found = found || got == want
			}
			if tc.wantMessage != found {
				t.Fatalf("indexed items = %v, want the delivery message present=%v", indexed, tc.wantMessage)
			}
		})
	}
}

// A recorded communicate whose tool result was never saved must render under
// the turn it names, at the recorded entry — not flushed into a later
// standalone steering turn that happens to come last. The index uses the
// recorded entry, so both readers must agree on its turn, item and row.
func TestPastEntryTurnsKeepsARecordedCommunicateOutOfALaterSteeringTurn(t *testing.T) {
	identity := func(turnID string, turn schema.Turn) schema.Turn {
		turn.Format, turn.TurnID = schema.TurnFormatIdentity, turnID
		return turn
	}
	// The assistant call carries inherited authorship: that is the shape whose
	// raw communicate arguments reach the pending-call flush, so clearing them
	// on the recorded delivery is what the test must exercise.
	call := identity("turn_6906", schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "working"},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "com1", Name: "communicate", Arguments: mustJSON(map[string]string{"content": "hi"})}},
	}}})
	call.Authorship = &schema.TranscriptAuthorship{Inherited: true}
	delivery := identity("turn_6906", schema.NewTurn(schema.TurnCommunicate, llm.User("")))
	delivery.Communicate = &schema.CommunicateInfo{CallID: "com1", Message: "hi", EndTurn: true}
	steering := identity("turn_steer", schema.NewTurn(schema.TurnSteering, llm.User("steer elsewhere")))
	steering.TurnKind, steering.SteeringSource = schema.TurnSpanDelivery, events.SteeringSourceUser
	cfg, pastEntry, path := seedIndexedPastSession(t,
		execution("turn_6906", schema.NewTurn(schema.TurnUserInput, llm.User("start"))),
		call,
		delivery,
		completedExecution("turn_6906"),
		steering,
	)
	describe := func(turnID string, item appwire.ThreadItem) string {
		return turnID + "|" + item.ID + "|" + item.Type + "|" + item.CallID + "|" + item.Status + "|" + item.Text
	}
	var indexed []string
	for _, candidate := range indexLatestWindow(t, path, appwire.TranscriptItemPageLimit).Candidates {
		indexed = append(indexed, describe(candidate.TurnID, candidate.Item))
	}
	var replayed []string
	for _, turn := range requirePastEntryTurns(t, cfg, pastEntry) {
		for _, item := range turn.Items {
			replayed = append(replayed, describe(turn.ID, item))
		}
	}
	if !reflect.DeepEqual(replayed, indexed) {
		t.Fatalf("replay items = %v, indexed = %v", replayed, indexed)
	}
	want := describe("turn_6906", appwire.ThreadItem{ID: "item_assistant_3_0", Type: "agentMessage", CallID: "com1", Status: appwire.TurnStatusCompleted, Text: "hi"})
	deliveries, steeringRows := 0, 0
	for _, got := range replayed {
		if got == want {
			deliveries++
		}
		if strings.HasPrefix(got, "turn_steer|") {
			steeringRows++
			if strings.Contains(got, "|agentMessage|") {
				t.Fatalf("replay items = %v, want no delivery under the steering turn", replayed)
			}
		}
	}
	if deliveries != 1 {
		t.Fatalf("replay items = %v, want the recorded delivery once under turn_6906", replayed)
	}
	if steeringRows != 1 {
		t.Fatalf("replay items = %v, want the steering delivery's own single row", replayed)
	}
}

// A saved row retains only its prompt's title projection, so a healthy full
// read must derive Preview and Name from the metadata it already decoded. The
// list projection keeps the row's bounded prefix: the roster never pays for a
// second title source, and a row without readable metadata still serves one.
func TestPastThreadDetailServesTheFullPromptTitle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := hubtest.SessionID(t)
	tail := "tail-beyond-the-title-prefix"
	prompt := strings.Repeat("header ", 40) + tail
	stateDir := filepath.Join(root, "projects", "project-detail-title-0000000000")
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: id, OriginalPrompt: prompt, UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}
	entry, ok := cfg.Past.Find(id)
	if !ok {
		t.Fatal("saved session is not indexed")
	}
	meta, err := entry.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	detail, err := projectPastEntryThread(t.Context(), cfg, entry, meta, pastEntryThreadProjection{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail.Preview, tail) || !strings.Contains(detail.Name, tail) {
		t.Fatalf("detail title %q / %q lost the prompt beyond the row's title prefix", detail.Preview, detail.Name)
	}
	listed, err := pastEntryThreadForList(t.Context(), cfg, entry)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(listed.Preview, tail) || strings.Contains(listed.Name, tail) {
		t.Fatal("list projection served the full prompt instead of the row's bounded prefix")
	}
}
