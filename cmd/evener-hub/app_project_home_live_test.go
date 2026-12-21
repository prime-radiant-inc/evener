package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

const liveHomeOrigin = "git@github.com:owner/home-a.git"

func seedLiveProjectHomeFixture(t *testing.T) (cfg hubcore.WebConfig, sessionID, home, runtimeDir string, want identifier.Project) {
	t.Helper()
	home = t.TempDir()
	runtimeDir = t.TempDir()
	want = wantProject(t, home)
	now := time.Unix(1700000000, 0).UTC()
	idx, id, _ := seedPastProjectState(t, "project-home", "", schema.SessionMeta{
		ProfileID:           "openai",
		Model:               "gpt-4o",
		ProjectDir:          home,
		ProjectGitOriginURL: liveHomeOrigin,
		EnvInfo: schema.EnvironmentInfo{
			WorkingDir:   runtimeDir,
			GitBranch:    "main",
			GitOriginURL: "git@github.com:owner/runtime-b.git",
		},
		CreatedAt: now,
		UpdatedAt: now,
	}, func(string, string) {})
	return hubcore.WebConfig{Past: idx}, id, home, runtimeDir, want
}

func liveThreadAtRuntime(id, runtimeDir string) appwire.Thread {
	return appwire.Thread{
		ID:        id,
		SessionID: id,
		Source:    appwire.LocalSourceID,
		CWD:       runtimeDir,
		Path:      filepath.Base(runtimeDir),
		Evener:    appwire.EvenerThread{Ref: appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: id}.String()},
	}
}

func assertLiveThreadHome(t *testing.T, thread appwire.Thread, home, runtimeDir string, want identifier.Project) {
	t.Helper()
	if thread.CWD != runtimeDir {
		t.Errorf("CWD = %q, want runtime dir %q", thread.CWD, runtimeDir)
	}
	if thread.ProjectDir != home {
		t.Errorf("ProjectDir = %q, want project home %q", thread.ProjectDir, home)
	}
	if thread.Path != filepath.Base(home) {
		t.Errorf("Path = %q, want home label %q", thread.Path, filepath.Base(home))
	}
	if thread.GitInfo == nil || thread.GitInfo.OriginURL != liveHomeOrigin {
		t.Errorf("GitInfo = %+v, want home origin %q", thread.GitInfo, liveHomeOrigin)
	}
	if thread.ProjectID != want.ID || thread.ProjectPath != want.CanonicalPath {
		t.Errorf("project = (%q, %q), want (%q, %q)", thread.ProjectID, thread.ProjectPath, want.ID, want.CanonicalPath)
	}
}

func TestLiveThreadReadMergeCarriesProjectHome(t *testing.T) {
	cfg, id, home, runtimeDir, want := seedLiveProjectHomeFixture(t)
	live := liveThreadAtRuntime(id, runtimeDir)
	params := appwire.ThreadReadParams{Ref: appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: id}.String()}

	t.Run("past entry merge", func(t *testing.T) {
		merged, err := mergePastThreadForRead(context.Background(), cfg, params, live, false)
		if err != nil {
			t.Fatalf("mergePastThreadForRead: %v", err)
		}
		assertLiveThreadHome(t, annotateThreadProject(merged), home, runtimeDir, want)
	})

	t.Run("saved item page merge", func(t *testing.T) {
		saved := appwire.Thread{
			ID: id, SessionID: id, CWD: runtimeDir, Path: filepath.Base(home),
			ProjectDir: home, GitInfo: &appwire.GitInfo{Branch: "main", OriginURL: liveHomeOrigin},
		}
		merged := mergeSavedPastThreadForRead(live, appwire.ThreadReadResponse{Thread: saved}, false)
		assertLiveThreadHome(t, annotateThreadProject(merged), home, runtimeDir, want)
	})
}

func TestResumedThreadResponseMergesProjectHome(t *testing.T) {
	cfg, id, home, runtimeDir, want := seedLiveProjectHomeFixture(t)
	sources := appsource.NewRegistry()
	sources.Add(&scriptedAppSource{id: appwire.LocalSourceID, thread: liveThreadAtRuntime(id, runtimeDir)})

	response, err := hubResumedThreadResponse(context.Background(), cfg, sources, id, id)
	if err != nil {
		t.Fatalf("hubResumedThreadResponse: %v", err)
	}
	assertLiveThreadHome(t, response.Thread, home, runtimeDir, want)
}

func TestResumeRosterDoubleCheckMergesProjectHome(t *testing.T) {
	cfg, sessionID, home, runtimeDir, want := seedLiveProjectHomeFixture(t)
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: appwire.LocalSourceID})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: liveThreadAtRuntime(sessionID, runtimeDir)}, nil
	})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	defer daemonHTTP.Close()

	runDir := t.TempDir()
	entry := rendezvous.Entry{
		PID:        106,
		Protocol:   appwire.ProtocolVersion,
		Endpoint:   "ws" + strings.TrimPrefix(daemonHTTP.URL, "http"),
		SourceID:   appwire.LocalSourceID,
		ThreadID:   sessionID,
		SessionID:  sessionID,
		WorkingDir: runtimeDir,
	}
	spawner := &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
		writeRendezvous(t, runDir, entry)
		return entry, nil
	}}
	cfg.RunDir = runDir
	cfg.Roster = hubcore.NewRoster(runDir, failedRPCProber{})
	cfg.Spawner = spawner
	response, err := resumeThreadLocked(context.Background(), cfg, newHubSourceRegistry(cfg), appwire.ThreadResumeParams{Session: sessionID})
	if err != nil {
		t.Fatalf("resumeThreadLocked: %v", err)
	}
	assertLiveThreadHome(t, response.Thread, home, runtimeDir, want)
}

func TestThreadStartResponseMergesProjectHome(t *testing.T) {
	cfg, sessionID, home, runtimeDir, want := seedLiveProjectHomeFixture(t)
	cfg.HubStateRoot = t.TempDir()
	cfg.LaunchConfigRoot = t.TempDir()
	cfg.Spawner = &fakeRPCSpawner{spawn: func(_ context.Context, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
		return rendezvous.Entry{
			PID:        201,
			Protocol:   appwire.ProtocolVersion,
			SourceID:   appwire.LocalSourceID,
			ThreadID:   sessionID,
			SessionID:  sessionID,
			WorkingDir: req.WorkingDir,
		}, nil
	}}
	sources := appsource.NewRegistry()
	sources.Add(&scriptedAppSource{id: appwire.LocalSourceID, thread: liveThreadAtRuntime(sessionID, runtimeDir)})

	response, err := hubThreadStart(context.Background(), cfg, sources, appwire.ThreadStartParams{
		Model: "openai/gpt-5", CWD: runtimeDir,
	})
	if err != nil {
		t.Fatalf("hubThreadStart: %v", err)
	}
	assertLiveThreadHome(t, response.Thread, home, runtimeDir, want)
}

func TestLiveSearchResultUsesProjectHomeWithoutPastRow(t *testing.T) {
	cfg, _, home, runtimeDir, _ := seedLiveProjectHomeFixture(t)
	cfg.Past = nil
	result := liveSearchResult(cfg, hubcore.LiveEntry{
		Entry:      rendezvous.Entry{SessionID: "unindexed-live", WorkingDir: runtimeDir},
		SessionID:  "unindexed-live",
		ProjectDir: home,
		Status:     appwire.ThreadStatusIdle,
	}, nil, time.Unix(1700000000, 0).UTC())
	if result.Project != filepath.Base(home) {
		t.Fatalf("live search Project = %q, want project home label %q", result.Project, filepath.Base(home))
	}
}

func TestFavoriteProjectAuthoritiesGroupLiveByProjectHome(t *testing.T) {
	_, _, home, runtimeDir, want := seedLiveProjectHomeFixture(t)
	authorities := favoriteProjectAuthorities(navigationSnapshot{
		live: []hubcore.LiveEntry{{
			Entry:      rendezvous.Entry{SessionID: "live-home", WorkingDir: runtimeDir},
			SessionID:  "live-home",
			ProjectDir: home,
		}},
		projectIdentities: map[string][]identifier.Project{home: {want}},
	})
	if len(authorities) != 1 || authorities[0].ID != want.ID {
		t.Fatalf("authorities = %+v, want one for project %q", authorities, want.ID)
	}
	if authorities[0].Quality != hubcore.FavoriteAuthorityComplete {
		t.Fatalf("authority quality = %q, want complete from the live home session", authorities[0].Quality)
	}
}
