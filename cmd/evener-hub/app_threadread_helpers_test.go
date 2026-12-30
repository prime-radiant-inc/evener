package hub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
)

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

func writeSkillFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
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

func requirePastEntryThread(t testing.TB, cfg hubcore.WebConfig, entry hubcore.PastEntry, includeTurns bool) appwire.Thread {
	t.Helper()
	thread, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), includeTurns)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}
	return thread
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

func isolateThreadSkillHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}
