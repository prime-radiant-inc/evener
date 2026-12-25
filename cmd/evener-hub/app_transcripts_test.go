package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
)

func TestHubRPCTranscriptTargetsUseEvenerParentRefs(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-repo-0000000000")
	parentID := buildRPCParentSession(t, stateDir)
	subID := "02wMz5Txv8Vo4rqb3QYZuV"
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID:              subID,
		ProfileID:       "openai",
		Model:           "gpt-5",
		EnvInfo:         schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		CreatedAt:       time.Now().UTC(),
		UpdatedAt:       time.Now().UTC(),
		TurnCount:       1,
		OriginalPrompt:  "inspect parent",
		ParentSessionID: parentID,
		IsSubagent:      true,
	}); err != nil {
		t.Fatal(err)
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	hub := newHubRPCTestServer(t, hubcore.WebConfig{Past: past})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	resp, err := appwiretest.ThreadTranscriptList(context.Background(), client, appwire.ThreadTranscriptListParams{
		Ref: appwire.Ref{SourceID: "local", ThreadID: parentID}.String(),
	})
	if err != nil {
		t.Fatalf("ThreadTranscriptList: %v", err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("targets=%+v, want main plus subagent", resp.Data)
	}
	if resp.Data[0].Kind != "main" || resp.Data[0].Ref != "local:"+parentID {
		t.Fatalf("main target=%+v", resp.Data[0])
	}
	if resp.Data[1].Kind != "subagent" || resp.Data[1].Ref != "local:"+subID || resp.Data[1].TurnsUsed != 1 {
		t.Fatalf("subagent target=%+v", resp.Data[1])
	}
}

func TestHubTranscriptTargetsIncludeRestartRequiredChildOfStableWorkspace(t *testing.T) {
	root := t.TempDir()
	stableID := buildRPCParentSession(t, filepath.Join(root, "projects", "project-repo-0000000000"))
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	entry := rendezvous.Entry{Protocol: "evener-appwire-v4", Endpoint: "ws://unused.test/rpc", ThreadID: stableID, SessionID: "current", WorkspaceRef: "local:" + stableID}
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{
			{Entry: entry, Status: appwire.ThreadStatusRestartRequired},
			{Entry: entry, SessionID: "child", OwnerSessionID: "current", ReadOnlyAlias: true, Status: appwire.ThreadStatusRestartRequired},
		}
	}, nil))
	response, err := hubThreadTranscriptList(context.Background(), hubcore.WebConfig{Past: past}, sources, appwire.ThreadTranscriptListParams{Ref: entry.WorkspaceRef})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Data) != 2 {
		t.Fatalf("want main and child transcript targets: %+v", response.Data)
	}
	child := response.Data[1]
	if child.Ref != "local:child" || child.ThreadID != "child" || child.Kind != "subagent" || child.Status != appwire.ThreadStatusRestartRequired {
		t.Fatalf("child transcript target = %+v", child)
	}
}

func TestHubTranscriptListPastFallbackDoesNotDiscoverSkills(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	sources := appsource.NewRegistry()
	sources.Add(&pastFallbackRelaySource{readErr: appwire.SessionUnavailable("live source unavailable")})
	var calls int
	previous := discoverPastThreadSkillCatalog
	discoverPastThreadSkillCatalog = func(schema.SessionMeta) pastThreadSkillCatalog {
		calls++
		return pastThreadSkillCatalog{Skills: []appwire.EvenerSkillInfo{{Name: "unexpected"}}}
	}
	t.Cleanup(func() { discoverPastThreadSkillCatalog = previous })

	response, err := hubThreadTranscriptList(context.Background(), cfg, sources, appwire.ThreadTranscriptListParams{
		Ref: "local:" + entry.Row().ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Data) == 0 || response.Data[0].Ref != "local:"+entry.Row().ID {
		t.Fatalf("transcript targets = %+v", response.Data)
	}
	if calls != 0 {
		t.Fatalf("transcript-list fallback made %d cold skill-discovery calls, want 0", calls)
	}
}

type threadDataSource struct {
	*scriptedAppSource
	listErr error
	readErr error
	threads []appwire.Thread
}

func (s *threadDataSource) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	if s.listErr != nil {
		return appwire.ThreadListResponse{}, s.listErr
	}
	return appwire.ThreadListResponse{Data: s.threads}, nil
}

func (s *threadDataSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if s.readErr != nil {
		return appwire.ThreadReadResponse{}, s.readErr
	}
	return s.scriptedAppSource.ReadThread(ctx, params)
}

func TestHubThreadTranscriptListIncludesRemoteRootAndItsSubagentOnce(t *testing.T) {
	root := appwire.Thread{ID: "root-id", Source: "remote", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}}
	child := appwire.Thread{
		ID: "child", Source: "remote", Name: "worker", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
		Evener: appwire.EvenerThread{Kind: "subagent", ParentRef: "remote:" + root.ID},
	}
	source := &threadDataSource{scriptedAppSource: &scriptedAppSource{id: "remote", thread: root}, threads: []appwire.Thread{root, child, child}}
	registry := appsource.NewRegistry()
	registry.Add(source)

	resp, err := hubThreadTranscriptList(context.Background(), hubcore.WebConfig{}, registry, appwire.ThreadTranscriptListParams{Ref: "remote:" + root.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 2 || resp.Data[0].Kind != "main" || resp.Data[0].Ref != "remote:"+root.ID ||
		resp.Data[1].Kind != "subagent" || resp.Data[1].Ref != "remote:child" || resp.Data[1].Source != "remote" {
		t.Fatalf("targets = %+v, want the remote main thread and its one subagent listed once", resp.Data)
	}
}

func TestHubThreadTranscriptListSurvivesASourceThatCannotList(t *testing.T) {
	root := appwire.Thread{ID: "root-id", Source: "remote", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}}
	source := &threadDataSource{scriptedAppSource: &scriptedAppSource{id: "remote", thread: root}, listErr: errors.New("list unavailable")}
	registry := appsource.NewRegistry()
	registry.Add(source)

	resp, err := hubThreadTranscriptList(context.Background(), hubcore.WebConfig{}, registry, appwire.ThreadTranscriptListParams{Ref: "remote:" + root.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 || resp.Data[0].Kind != "main" || resp.Data[0].Ref != "remote:"+root.ID {
		t.Fatalf("targets = %+v, want only the main thread when its source cannot list", resp.Data)
	}
}

func TestHubTranscriptRootFallsBackToTheSavedSessionWhenTheSourceCannotRead(t *testing.T) {
	past, _, id := pastIndexFixture(t)
	cfg := hubcore.WebConfig{Past: past}
	failing := &threadDataSource{scriptedAppSource: &scriptedAppSource{id: "remote"}, readErr: errors.New("read failed")}
	registry := appsource.NewRegistry()
	registry.Add(failing)

	if _, err := hubTranscriptRoot(context.Background(), cfg, registry, "remote:missing"); !errors.Is(err, failing.readErr) {
		t.Fatalf("root of an unreadable remote thread = %v, want the source's read error", err)
	}
	got, err := hubTranscriptRoot(context.Background(), cfg, registry, "local:"+id)
	if err != nil || got.ID != id {
		t.Fatalf("root of a saved session = %+v, %v, want the saved thread", got, err)
	}
	if _, err := hubTranscriptRoot(context.Background(), cfg, registry, "malformed"); err == nil {
		t.Fatal("root of a malformed ref succeeded")
	}
}

func TestThreadRefPrefersTheRecordedRefThenBuildsOneFromSourceAndID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		thread appwire.Thread
		want   string
	}{
		{"recorded ref is returned as is", appwire.Thread{Evener: appwire.EvenerThread{Ref: " direct "}}, " direct "},
		{"source and id", appwire.Thread{Source: "src", ID: "id"}, "src:id"},
		{"source and session id", appwire.Thread{Source: "src", SessionID: "sid"}, "src:sid"},
		{"id without source", appwire.Thread{ID: "id"}, ""},
		{"source without id", appwire.Thread{Source: "src"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := threadRef(tc.thread); got != tc.want {
				t.Fatalf("threadRef = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTranscriptTargetSourceUsesTheRefSourceOrTheFallback(t *testing.T) {
	if got := transcriptTargetSource(appwire.Ref{SourceID: "src", ThreadID: "id"}.String(), "fallback"); got != "src" {
		t.Fatalf("source of a valid ref = %q, want src", got)
	}
	if got := transcriptTargetSource("bad", "fallback"); got != "fallback" {
		t.Fatalf("source of an unparseable ref = %q, want fallback", got)
	}
}
