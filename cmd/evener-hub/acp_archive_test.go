package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

func savedACPThread(t *testing.T) (cfg hubcore.WebConfig, id, cwd string) {
	t.Helper()
	return savedACPThreadWithReceipts(t, 1)
}

func savedACPThreadWithReceipts(t testing.TB, receipts int) (cfg hubcore.WebConfig, id, cwd string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-past-0000000000")
	cwd = t.TempDir()
	id = identifier.MustNewSessionID()
	s, err := acpbridge.Open(stateDir, id, "fixture", cwd)
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := s.Begin("first", "one observation", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(r.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("observed"))); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(r.TurnID, "completed", ""); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < receipts; i++ {
		if _, _, err := s.Interrupt(fmt.Sprintf("idle-stop-%d", i), ""); !errors.Is(err, acpbridge.ErrConflict) {
			t.Fatalf("record idle stop: %v", err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	indexPastTranscriptForTest(t, stateDir, id)
	cfg = hubcore.WebConfig{StateDir: root, RunDir: t.TempDir(), Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*")), ResumeLocks: hubcore.NewResumeLocks()}
	return cfg, id, cwd
}

func indexedACPArchiveList(t testing.TB, receipts int) func() {
	t.Helper()
	cfg, id, _ := savedACPThreadWithReceipts(t, receipts)
	sources := appsource.NewRegistry()
	return func() {
		list, err := hubThreadList(t.Context(), cfg, sources, appwire.ThreadListParams{})
		if err != nil || len(list.Data) != 1 || list.Data[0].ID != id || list.Data[0].Evener.Harness != "fixture" || list.Data[0].Evener.Capabilities != savedACPCapabilities() {
			t.Fatalf("indexed archive list: %+v, %v", list.Data, err)
		}
	}
}

func TestIndexedACPArchiveListCostIndependentOfReceipts(t *testing.T) {
	one := testing.AllocsPerRun(5, indexedACPArchiveList(t, 1))
	many := testing.AllocsPerRun(5, indexedACPArchiveList(t, 128))
	if many > one+20 {
		t.Fatalf("indexed list allocated %.0f times with 1 receipt and %.0f with 128", one, many)
	}
}

func TestSavedACPReadResolvesOwnerDespiteStaleIndex(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	entry, _ := cfg.Past.Find(id)
	stale := entry.Row()
	stale.ACPHarness = "stale"
	thread, err := pastEntryThread(t.Context(), cfg, entry, pastThreadMeta(t, entry), false)
	if err != nil || thread.Evener.Harness != "fixture" {
		t.Fatalf("saved read harness=%q, err=%v", thread.Evener.Harness, err)
	}
}

func TestListedACPArchiveWithPartialIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, journal, metadata string
	}{
		{"marker only", "valid", "missing"},
		{"corrupt marker only", "corrupt", "missing"},
		{"corrupt metadata", "valid", "corrupt"},
		{"missing marker", "missing", "valid"},
		{"corrupt marker", "corrupt", "valid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, id, _ := savedACPThread(t)
			entry, _ := cfg.Past.Find(id)
			for path, state := range map[string]string{
				acpMarkerPath(t, cfg, id):                  tc.journal,
				schema.SessionMetaPath(entry.StateDir, id): tc.metadata,
			} {
				var err error
				switch state {
				case "missing":
					err = os.Remove(path)
				case "corrupt":
					err = os.WriteFile(path, []byte("{"), 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			// The listed row is the resident skeleton: its archive label was baked
			// when the index read the session, and a later damaged journal or
			// meta.json cannot relabel it or fail the read. Identity and the
			// archive capability set still answer every case.
			row, err := pastEntryThreadSkeleton(t.Context(), cfg, entry)
			if err != nil || row.Evener.Harness != "fixture" || !row.Evener.ResumeRequired || row.Evener.Capabilities != savedACPCapabilities() {
				t.Fatalf("archive row: %+v, %v", row.Evener, err)
			}
		})
	}
}

func BenchmarkIndexedACPArchiveList(b *testing.B) {
	for _, receipts := range []int{1, 128} {
		b.Run(fmt.Sprintf("receipts-%d", receipts), func(b *testing.B) {
			list := indexedACPArchiveList(b, receipts)
			b.ReportAllocs()
			for b.Loop() {
				list()
			}
		})
	}
}

func setSavedACPLaunchLayers(t *testing.T, cfg *hubcore.WebConfig, cwd string, host, project launchconfig.Layer) {
	t.Helper()
	cfg.LaunchConfigRoot = t.TempDir()
	paths, err := launchconfig.PathsFor(cfg.LaunchConfigRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := launchconfig.SaveLayer(paths.Global, host); err != nil {
		t.Fatal(err)
	}
	if err := launchconfig.SaveLocalLayer(paths, cwd, project, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestSavedACPHistoryIsReadOnly(t *testing.T) {
	for _, journal := range []string{"intact", "missing", "damaged"} {
		t.Run(journal, func(t *testing.T) {
			cfg, id, cwd := savedACPThread(t)
			setSavedACPLaunchLayers(t, &cfg, cwd, launchconfig.Layer{Sandbox: "restricted"}, launchconfig.Layer{})
			if journal == "missing" {
				if err := os.Remove(acpMarkerPath(t, cfg, id)); err != nil {
					t.Fatal(err)
				}
			}
			if journal == "damaged" {
				if err := os.WriteFile(acpMarkerPath(t, cfg, id), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ref := localAppRef(id)
			hub := newHubRPCTestServer(t, cfg)
			defer hub.Close()
			client := dialHubRPCInitialized(t, hub)
			read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
			if err != nil {
				t.Fatal(err)
			}
			list, err := client.ThreadList(t.Context(), appwire.ThreadListParams{})
			if err != nil {
				t.Fatal(err)
			}
			if len(list.Data) != 1 || len(read.Thread.Turns) != 1 || len(read.Thread.Turns[0].Items) == 0 || read.Thread.Turns[0].Items[0].Text != "one observation" {
				t.Fatalf("history turns=%+v list=%+v", read.Thread.Turns, list.Data)
			}
			// The turns read is served from the hub's own saved index, so it carries
			// WindowRead like any paged saved history; the list row is built without it.
			for _, check := range []struct {
				row    string
				thread appwire.Thread
				want   appwire.ThreadCapabilities
			}{
				{"read", read.Thread, appwire.ThreadCapabilities{PageBefore: true, WindowRead: true}},
				{"list", list.Data[0], appwire.ThreadCapabilities{PageBefore: true}},
			} {
				if check.thread.Evener.Harness != "fixture" || check.thread.Evener.Profile != "" || check.thread.Evener.Capabilities != check.want || !check.thread.Evener.ResumeRequired || check.thread.Evener.ResumeOnlyFoldable {
					t.Errorf("saved %s owner=%+v", check.row, check.thread.Evener)
				}
			}
			renameErr := client.ThreadNameSet(t.Context(), appwire.ThreadNameSetParams{Ref: ref, Name: "rewrite"})
			requireArchiveRefusal(t, "rename", renameErr, journal == "intact")
			forkErr := client.Request(t.Context(), appwire.MethodThreadFork, appwire.ThreadForkParams{Ref: ref, Aside: true}, &appwire.ThreadForkResponse{})
			requireArchiveRefusal(t, "fork", forkErr, journal == "intact")
		})
	}
}

func requireArchiveRefusal(t *testing.T, operation string, err error, intact bool) {
	t.Helper()
	if err == nil {
		t.Fatalf("archive %s succeeded", operation)
	}
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("archive %s error = %T (%v), want a typed WireError", operation, err, err)
	}
	if wire.Code != appwire.CodeUnavailable {
		t.Fatalf("archive %s code = %d (%v), want CodeUnavailable", operation, wire.Code, err)
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorActionUnavailable {
		t.Fatalf("archive %s data = %#v, want action unavailable", operation, wire.Data)
	}
	if intact {
		if data.Cause != "" {
			t.Fatalf("intact archive %s cause = %q, want empty", operation, data.Cause)
		}
		return
	}
	if data.Cause == "" || data.Cause == wire.Message {
		t.Fatalf("damaged archive %s carries no separate diagnostic: message=%q cause=%q", operation, wire.Message, data.Cause)
	}
}

func TestResumeRefusalCarriesDiagnosticAndStaysResumable(t *testing.T) {
	acpTestHost(t)
	netOff := false
	for _, tc := range []struct {
		name          string
		host, project launchconfig.Layer
		allow         bool
		missingPath   bool
		wantClass     acpdiag.Class
	}{
		{"host confinement", launchconfig.Layer{Sandbox: "restricted"}, launchconfig.Layer{Sandbox: "off"}, false, false, acpdiag.ClassSandboxRefused},
		{"saved workspace confinement", launchconfig.Layer{Sandbox: "off"}, launchconfig.Layer{Sandbox: "read-only"}, false, false, acpdiag.ClassSandboxRefused},
		{"network preference only", launchconfig.Layer{Sandbox: "off"}, launchconfig.Layer{SandboxNet: &netOff}, true, false, ""},
		{"harness no longer resolves", launchconfig.Layer{Sandbox: "off"}, launchconfig.Layer{}, false, true, acpdiag.ClassSpawnFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, id, cwd := savedACPThread(t)
			setSavedACPLaunchLayers(t, &cfg, cwd, tc.host, tc.project)
			root, err := userdirs.DefaultStateRoot()
			if err != nil {
				t.Fatal(err)
			}
			if tc.missingPath {
				missing := filepath.Join(t.TempDir(), "no-such-agent")
				if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(fmt.Sprintf("[[harness]]\nid='fixture'\ncommand=%q\n", missing)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg.Spawner = &HubSpawner{EvenerBinary: filepath.Join(t.TempDir(), "no-executable"), RunDir: cfg.RunDir}
			// Observe admission without starting a process, even if the policy regresses.
			var admitted atomic.Bool
			original := startResumeChild
			t.Cleanup(func() { startResumeChild = original })
			startResumeChild = func(*exec.Cmd) (resumeChild, error) {
				admitted.Store(true)
				return resumeChild{}, os.ErrNotExist
			}
			hub := newHubRPCTestServer(t, cfg)
			defer hub.Close()
			client := dialHubRPCInitialized(t, hub)
			ref := localAppRef(id)
			err = client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref}, &appwire.ThreadResumeResponse{})
			switch {
			case tc.allow:
				assertWireCode(t, err, appwire.CodeUnavailable)
			case tc.missingPath:
				assertWireCode(t, err, appwire.CodeUnavailable)
			default:
				assertWireCode(t, err, appwire.CodeInvalidParams)
			}
			if admitted.Load() != tc.allow {
				t.Errorf("replacement admitted = %t, want %t", admitted.Load(), tc.allow)
			}
			if tc.wantClass != "" {
				data := decodeWireDiagnosticData(t, err)
				if data.Diagnostic == nil || data.Diagnostic.Class != string(tc.wantClass) || data.DiagnosticText == "" {
					t.Fatalf("refusal data = %+v, want class %q", data, tc.wantClass)
				}
			}
			read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref})
			if err != nil || !read.Thread.Evener.ResumeRequired {
				t.Errorf("thread after refused resume: resumeRequired=%t err=%v", read.Thread.Evener.ResumeRequired, err)
			}
			if _, found, loadErr := acpdiag.Load(root, "fixture"); loadErr != nil || found {
				t.Errorf("a hub-side refusal recorded history: found=%t err=%v", found, loadErr)
			}
		})
	}
}

func TestSavedACPLossAndExplicitResume(t *testing.T) {
	for _, mode := range []string{"indexed", "stopped", "unindexed", "damaged", "missing"} {
		t.Run(mode, func(t *testing.T) {
			acpTestHost(t)
			cfg, id, cwd := savedACPThread(t)
			ref := localAppRef(id)
			if mode == "stopped" {
				stageResumeOnlyFenceConfirmedExit(t, cfg.ResumeLocks, id)
			}
			if mode == "unindexed" {
				cfg.Past = hubcore.NewPastIndex("")
			}
			if mode == "damaged" {
				if err := os.WriteFile(acpMarkerPath(t, cfg, id), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "missing" {
				if err := os.Remove(acpMarkerPath(t, cfg, id)); err != nil {
					t.Fatal(err)
				}
			}
			capture := filepath.Join(t.TempDir(), "calls")
			bin := filepath.Join(t.TempDir(), "owner")
			err := os.WriteFile(bin, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" >> %q\nexit 7\n", capture)), 0700)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Spawner = &HubSpawner{Cfg: Config{DaemonIdleTimeout: 23 * time.Second}, EvenerBinary: bin, RunDir: cfg.RunDir}
			hub := newHubRPCTestServer(t, cfg)
			defer hub.Close()
			client := dialHubRPCInitialized(t, hub)
			read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
			// The saved read pages through the hub's index, so it advertises
			// WindowRead alongside PageBefore.
			if err != nil || read.Thread.Evener.Harness != "fixture" || read.Thread.Evener.Capabilities != (appwire.ThreadCapabilities{PageBefore: true, WindowRead: true}) || len(read.Thread.Turns) != 1 || len(read.Thread.Turns[0].Items) == 0 || read.Thread.Turns[0].Items[0].Text != "one observation" {
				t.Errorf("cold history: turns=%d owner=%q send=%t err=%v", len(read.Thread.Turns), read.Thread.Evener.Harness, read.Thread.Evener.Capabilities.Send, err)
			}
			if mode == "missing" && client.ThreadNameSet(t.Context(), appwire.ThreadNameSetParams{Ref: ref, Name: "changed"}) == nil {
				t.Error("rewrote a partial archive")
			}
			_, err = client.TurnStart(t.Context(), appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: id, ClientMutationID: "retry", Input: []appwire.InputItem{{Type: "text", Text: "do not resend"}}})
			if err == nil {
				t.Fatal("cold send admitted")
			}
			if b, err := os.ReadFile(capture); !os.IsNotExist(err) {
				t.Fatalf("implicit launch %q, err=%v", b, err)
			}
			err = client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref}, &appwire.ThreadResumeResponse{})
			if err == nil {
				t.Fatal("worker exited without rendezvous")
			}
			b, err := os.ReadFile(capture)
			if mode == "damaged" || mode == "missing" {
				if !os.IsNotExist(err) {
					t.Fatalf("damaged marker launched %q, err=%v", b, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Fields(string(b))
			want := []string{"serve", "--addr", rendezvous.UnixListenAddr, "--resume", id, "--dir", cwd, "--state-dir", filepath.Join(cfg.StateDir, "projects", "project-past-0000000000"), "--run-dir", cfg.RunDir, "--acp-harness", "fixture"}
			if !slices.Equal(args, want) {
				t.Fatalf("resume argv = %q", args)
			}
		})
	}
}

func TestSavedACPUnindexedHistoryPaging(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	cfg.Past = hubcore.NewPastIndex("")
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	ref := localAppRef(id)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: appwire.ItemsViewOutline, ItemLimit: 1})
	if err != nil || read.Snapshot == nil || read.OlderCursor == "" {
		t.Fatalf("unindexed opening read=%+v err=%v", read, err)
	}
	positions := outlineItemPositions(t, read.Thread.Turns)
	fetched, err := client.ThreadHistoryItemsFetch(t.Context(), appwire.ThreadHistoryItemsFetchParams{Ref: ref, Incarnation: read.Snapshot.Incarnation, Positions: positions})
	if err != nil || len(fetched.Items) != 1 {
		t.Errorf("hydrated items=%+v err=%v", fetched.Items, err)
	}
	page, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{Ref: ref, Cursor: read.OlderCursor, ItemLimit: 1, ItemsView: appwire.ItemsViewOutline})
	if err != nil || len(page.Data) != 1 {
		t.Errorf("older page=%+v err=%v", page.Data, err)
	}
}

func TestACPOwnerIdlePolicy(t *testing.T) {
	for _, path := range []string{"start", "fresh", "abandoned", "joined"} {
		t.Run(path, func(t *testing.T) {
			checkACPOwnerPolicy(t, path, false)
		})
		if path != "start" {
			t.Run(path+"-archived", func(t *testing.T) {
				checkACPOwnerPolicy(t, path, true)
			})
		}
	}
}

func checkACPOwnerPolicy(t *testing.T, path string, archived bool) {
	cfg, id, _ := savedACPThread(t)
	cfg.DaemonIdleTimeout = time.Hour
	cfg.Archive = newArchiveDecisionStore(t)
	if err := cfg.Archive.Set("", "session", id, archived, time.Now()); err != nil {
		t.Fatal(err)
	}
	entry := residentEntryForTest(t, os.Getpid())
	entry.SessionID, entry.ThreadID, entry.WorkspaceRef = id, id, localAppRef(id)
	thread := appwire.Thread{ID: id, SessionID: id, Source: "local", Evener: appwire.EvenerThread{Ref: localAppRef(id), Harness: "fixture"}}
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "owner", SourceID: "local"})
	var rec idleTimeoutRecorder
	appserver.HandleTyped(daemon.Router(), appwire.MethodEvenerDaemonIdleTimeoutSet, func(_ context.Context, params appwire.DaemonIdleTimeoutSetParams) (appwire.DaemonIdleTimeoutSetResponse, error) {
		if lock := cfg.ResumeLocks.For(id); lock.TryLock() {
			lock.Unlock()
			t.Error("archive policy delivered outside session ownership")
		}
		rec.record(params)
		return appwire.DaemonIdleTimeoutSetResponse{Lifecycle: *residentLifecycleForTest()}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: thread}, nil
	})
	owner := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	defer owner.Close()
	entry.Endpoint = "ws" + strings.TrimPrefix(owner.URL, "http")
	cfg.Spawner = &fakeRPCSpawner{
		spawn:  func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) { return entry, nil },
		resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) { return entry, nil },
	}
	hub, web := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()
	if path == "start" {
		client := dialHubRPCInitialized(t, hub)
		var response appwire.ThreadStartResponse
		if err := client.Request(t.Context(), appwire.MethodThreadStart, appwire.ThreadStartParams{Harness: "fixture", CWD: acpTestHost(t)}, &response); err != nil {
			t.Fatal(err)
		}
	} else if path == "fresh" {
		client := dialHubRPCInitialized(t, hub)
		var response appwire.ThreadResumeResponse
		if err := client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: localAppRef(id)}, &response); err != nil {
			t.Fatal(err)
		}
	} else {
		claim, _ := cfg.ResumeLocks.ClaimPendingLaunch(id, resumeRendezvousTimeout)
		claim.HandOff()
		claim.Settle(entry, nil)
		if path == "abandoned" {
			finishAbandonedResume(web.cfg, web.sources, id, claim, true)
		} else {
			lock := cfg.ResumeLocks.For(id)
			lock.Lock()
			_, err := joinPendingResume(t.Context(), web.cfg, web.sources, id, claim, "", true)
			lock.Unlock()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	want := cfg.DaemonIdleTimeout
	if archived {
		want = archivedSessionIdleTimeout
	}
	if got := rec.recorded(); len(got) != 1 || got[0].Archived != archived || got[0].TimeoutMillis != appwire.DurationMillis(want) || got[0].Identity != daemonIdentity(entry) {
		t.Fatalf("fresh owner received archive policy %+v", got)
	}
}

func TestSavedACPReattachLiveOwner(t *testing.T) {
	cfg, id, cwd := savedACPThread(t)
	setSavedACPLaunchLayers(t, &cfg, cwd, launchconfig.Layer{Sandbox: "restricted"}, launchconfig.Layer{})
	thread := appwire.Thread{ID: id, SessionID: id, Source: "local", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}, Evener: appwire.EvenerThread{Ref: localAppRef(id), Harness: "fixture", InstanceID: "detached-owner", Capabilities: appwire.ThreadCapabilities{Send: true}}}
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "owner", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadList, func(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		return appwire.ThreadListResponse{Data: []appwire.Thread{thread}}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: thread}, nil
	})
	owner := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	defer owner.Close()
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: os.Getpid(), Protocol: appwire.ProtocolVersion, Endpoint: "ws" + strings.TrimPrefix(owner.URL, "http"), SourceID: "local", ThreadID: id, SessionID: id})
	cfg.Spawner = &HubSpawner{EvenerBinary: filepath.Join(t.TempDir(), "must-not-spawn")}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	var response appwire.ThreadResumeResponse
	if err := client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: thread.Evener.Ref}, &response); err != nil {
		t.Fatal(err)
	}
	got := response.Thread.Evener
	if got.Harness != thread.Evener.Harness || got.InstanceID != thread.Evener.InstanceID || !got.Capabilities.Send || got.Capabilities.ForkFromTurn || got.ResumeRequired {
		t.Fatalf("live owner=%+v", got)
	}
	list, err := client.ThreadList(t.Context(), appwire.ThreadListParams{})
	if err != nil || len(list.Data) != 1 {
		t.Fatalf("reattached list: %+v %v", list, err)
	}
	if got := list.Data[0].Evener; got.Harness != thread.Evener.Harness || !got.Capabilities.Send || got.Capabilities.ForkFromTurn {
		t.Fatalf("reattached list owner=%+v", got)
	}
}

// A resume that lands on a history-only owner (the harness could not serve
// the restore) still succeeds as a resume: the saved history is readable, so
// the response must carry the owner's failure envelope. The envelope's
// failure title is what the clients render to explain the read-only
// conversation, so a hub that dropped it would leave nothing to show.
func TestSavedACPResumeCarriesHarnessFailure(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	title := "Saved conversation. This harness could not restore its session."
	thread := appwire.Thread{ID: id, SessionID: id, Source: "local", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusSystemError}, Evener: appwire.EvenerThread{Ref: localAppRef(id), Harness: "fixture", InstanceID: "history-only", Capabilities: appwire.ThreadCapabilities{WindowRead: true}, Failure: &appwire.ThreadFailure{Title: title}}}
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "owner", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadList, func(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		return appwire.ThreadListResponse{Data: []appwire.Thread{thread}}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: thread}, nil
	})
	owner := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	defer owner.Close()
	writeRendezvous(t, cfg.RunDir, rendezvous.Entry{PID: os.Getpid(), Protocol: appwire.ProtocolVersion, Endpoint: "ws" + strings.TrimPrefix(owner.URL, "http"), SourceID: "local", ThreadID: id, SessionID: id})
	cfg.Spawner = &HubSpawner{EvenerBinary: filepath.Join(t.TempDir(), "must-not-spawn")}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	var response appwire.ThreadResumeResponse
	if err := client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: thread.Evener.Ref}, &response); err != nil {
		t.Fatal(err)
	}
	if response.Thread.Status.Type != appwire.ThreadStatusSystemError || response.Thread.Evener.Failure == nil || response.Thread.Evener.Failure.Title != title || response.Thread.Evener.Capabilities.Send {
		t.Fatalf("resumed failed generation: status=%s failure=%+v send=%t", response.Thread.Status.Type, response.Thread.Evener.Failure, response.Thread.Evener.Capabilities.Send)
	}
}

func acpMarkerPath(t *testing.T, cfg hubcore.WebConfig, id string) string {
	t.Helper()
	entry, ok := cfg.Past.Find(id)
	if !ok {
		t.Fatal("missing archive")
	}
	dir, err := schema.SessionDir(entry.StateDir, id)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "acp.json")
}

func TestSavedACPCrashMarkerListIsReadOnly(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	cfg.Past = hubcore.NewPastIndex("")
	cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{Entry: rendezvous.Entry{PID: 104, Endpoint: "ws://127.0.0.1:1/rpc", Protocol: appwire.ProtocolVersion, SourceID: "local", ThreadID: id, SessionID: id}, SessionID: id, Status: appwire.ThreadStatusSystemError, Crashed: true})
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	list, err := client.ThreadList(t.Context(), appwire.ThreadListParams{})
	if err != nil || len(list.Data) != 1 {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	got := list.Data[0].Evener
	if got.Harness != "fixture" || !got.Crashed || got.Capabilities != (appwire.ThreadCapabilities{PageBefore: true}) || !got.ResumeRequired || got.ResumeOnlyFoldable {
		t.Fatalf("crashed archive=%+v", got)
	}
	if err := schema.SaveSessionMeta(cfg.StateDir, schema.SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	list, err = client.ThreadList(t.Context(), appwire.ThreadListParams{})
	if err != nil || len(list.Data) != 1 || list.Data[0].Evener.Capabilities.Send || !list.Data[0].Evener.ResumeRequired {
		t.Fatalf("ambiguous owner: list=%+v err=%v", list, err)
	}
}

func TestSavedACPRelayCloseWithholdsNativeControls(t *testing.T) {
	thread := appwire.Thread{ID: "archived", Source: "local", Evener: appwire.EvenerThread{Ref: "local:archived", Harness: "fixture"}}
	deliveries := make(chan appsource.RelayDelivery, 1)
	handoff := &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})}
	client := relayedNotificationClient(t, thread, deliveries, handoff)
	deliveries <- appsource.RelayDelivery{Notification: appwire.Notification{Method: appwire.NotifyThreadStatusChanged, Params: testRawJSON(t, appwire.ThreadStatusChangedParams{ThreadID: thread.ID, Ref: thread.Evener.Ref, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusClosed}})}, Acknowledge: func() {}}
	var changed appwire.ThreadStatusChangedParams
	if err := json.Unmarshal((<-client.Notifications()).Params, &changed); err != nil {
		t.Fatal(err)
	}
	want := appwire.ThreadCapabilities{PageBefore: true}
	if changed.Capabilities == nil || *changed.Capabilities != want {
		t.Errorf("close capabilities=%+v", changed.Capabilities)
	}
	if got := relayGaveUpCapabilities(hubcore.WebConfig{}, thread.Evener.Ref, thread); got == nil || *got != want {
		t.Errorf("lost owner capabilities=%+v", got)
	}
}

func TestResumeMalformedLaunchConfigCarriesNoDiagnostic(t *testing.T) {
	acpTestHost(t)
	cfg, id, cwd := savedACPThread(t)
	setSavedACPLaunchLayers(t, &cfg, cwd, launchconfig.Layer{}, launchconfig.Layer{})
	paths, err := launchconfig.PathsFor(cfg.LaunchConfigRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ProjectFile, []byte("sandbox = [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.Spawner = &HubSpawner{EvenerBinary: filepath.Join(t.TempDir(), "no-executable"), RunDir: cfg.RunDir}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	err = client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: localAppRef(id)}, &appwire.ThreadResumeResponse{})
	if err == nil {
		t.Fatal("malformed launch config was admitted")
	}
	wire, _ := wireErrorData(t, err)
	if wire.Code == appwire.CodeInvalidParams {
		t.Fatalf("launch config failure took the sandbox refusal code: %v", err)
	}
	if data := decodeWireDiagnosticData(t, err); data.Diagnostic != nil || data.DiagnosticText != "" {
		t.Fatalf("launch config failure carries a harness diagnostic: %+v", data)
	}
}

func savedHarnessFailureForTest() acpdiag.Diagnostic {
	return acpdiag.Diagnostic{ID: "fixture", Time: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), Class: acpdiag.ClassTimedOut, Stderr: "boom", Error: "exited"}
}

func TestSavedACPReadServesHarnessFailure(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	entry, _ := cfg.Past.Find(id)
	saved := savedHarnessFailureForTest()
	if err := acpbridge.SaveHarnessFailure(entry.StateDir, id, saved); err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: localAppRef(id)})
	if err != nil {
		t.Fatal(err)
	}
	got := read.Thread.Evener
	if got.HarnessFailure == nil || got.HarnessFailure.Class != string(saved.Class) || !got.ResumeRequired {
		t.Fatalf("saved read failure=%+v resumeRequired=%t, want class %q", got.HarnessFailure, got.ResumeRequired, saved.Class)
	}
	if got.HarnessFailureText == "" {
		t.Fatal("saved read carries the diagnostic without its text")
	}
	list, err := client.ThreadList(t.Context(), appwire.ThreadListParams{})
	if err != nil || len(list.Data) != 1 {
		t.Fatalf("list: %+v, %v", list.Data, err)
	}
	if row := list.Data[0].Evener; row.HarnessFailure != nil || row.HarnessFailureText != "" {
		t.Fatalf("list row carries the harness failure: %+v", row)
	}
}

func TestSavedACPReadSkipsUnreadableHarnessFailure(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	entry, _ := cfg.Past.Find(id)
	if err := acpbridge.SaveHarnessFailure(entry.StateDir, id, savedHarnessFailureForTest()); err != nil {
		t.Fatal(err)
	}
	dir, err := schema.SessionDir(entry.StateDir, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "acp-harness-failure.json"), []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: localAppRef(id)})
	if err != nil {
		t.Fatalf("a truncated harness failure broke the read: %v", err)
	}
	if read.Thread.Evener.HarnessFailure != nil || read.Thread.Evener.HarnessFailureText != "" || !read.Thread.Evener.ResumeRequired {
		t.Fatalf("saved read = %+v", read.Thread.Evener)
	}
}

func TestSavedACPMetadataReadOmitsHarnessFailure(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	entry, _ := cfg.Past.Find(id)
	if err := acpbridge.SaveHarnessFailure(entry.StateDir, id, savedHarnessFailureForTest()); err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	var resp appwire.ThreadReadResponse
	if err := client.Request(t.Context(), appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: localAppRef(id)}, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Thread.Evener.HarnessFailure != nil || resp.Thread.Evener.HarnessFailureText != "" {
		t.Fatalf("metadata read carries the harness failure: %+v %q", resp.Thread.Evener.HarnessFailure, resp.Thread.Evener.HarnessFailureText)
	}
}

func TestSavedACPReadKeepsHarnessFailureWhenTheMetaFileIsUnreadable(t *testing.T) {
	cfg, id, _ := savedACPThread(t)
	entry, _ := cfg.Past.Find(id)
	saved := savedHarnessFailureForTest()
	if err := acpbridge.SaveHarnessFailure(entry.StateDir, id, saved); err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(entry.StateDir, "sessions", id+".meta.json")
	if err := os.WriteFile(metaPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: localAppRef(id)})
	if err != nil {
		t.Fatalf("saved read with an unreadable metadata file: %v", err)
	}
	got := read.Thread.Evener
	if got.HarnessFailure == nil || got.HarnessFailure.Class != string(saved.Class) || !got.ResumeRequired {
		t.Fatalf("degraded read failure=%+v resumeRequired=%t, want class %q", got.HarnessFailure, got.ResumeRequired, saved.Class)
	}
	if got.HarnessFailureText == "" {
		t.Fatal("degraded read carries the diagnostic without its text")
	}
	var meta appwire.ThreadReadResponse
	if err := client.Request(t.Context(), appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: localAppRef(id)}, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Thread.Evener.HarnessFailure != nil || meta.Thread.Evener.HarnessFailureText != "" {
		t.Fatalf("metadata read carries the harness failure: %+v", meta.Thread.Evener)
	}
}
