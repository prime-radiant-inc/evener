package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/testwait"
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
	switch path {
	case "start":
		client := dialHubRPCInitialized(t, hub)
		var response appwire.ThreadStartResponse
		if err := client.Request(t.Context(), appwire.MethodThreadStart, appwire.ThreadStartParams{Harness: "fixture", CWD: acpTestHost(t)}, &response); err != nil {
			t.Fatal(err)
		}
	case "fresh":
		client := dialHubRPCInitialized(t, hub)
		var response appwire.ThreadResumeResponse
		if err := client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: localAppRef(id)}, &response); err != nil {
			t.Fatal(err)
		}
	default:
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

// savedACPChildThread builds one archived ACP root and one archived ACP child
// inside it, indexed together. The child is what a delegated ACP run leaves
// behind: a hosted session with its own saved meta, no daemon, and a lineage
// pointing at the root.
func savedACPChildThread(t *testing.T) (cfg hubcore.WebConfig, rootID, childID, cwd string) {
	t.Helper()
	cfg, rootID, cwd = savedACPThread(t)
	entry, ok := cfg.Past.Find(rootID)
	if !ok {
		t.Fatal("root archive is not indexed")
	}
	childID = identifier.MustNewSessionID()
	archiveACPChild(t, cfg, entry.StateDir, rootID, childID, cwd)
	return cfg, rootID, childID, cwd
}

func archiveACPChild(t *testing.T, cfg hubcore.WebConfig, stateDir, rootID, childID, cwd string) {
	t.Helper()
	child, err := acpbridge.Open(stateDir, childID, "fixture", cwd, acpbridge.WithChild(acpbridge.ChildLineage{
		ParentSessionID:      rootID,
		JobTreeRootSessionID: rootID,
		ACPHarness:           "fixture",
		Name:                 "alpha",
	}))
	if err != nil {
		t.Fatalf("open the archived child: %v", err)
	}
	if err := child.Close(); err != nil {
		t.Fatalf("close the archived child: %v", err)
	}
	indexPastTranscriptForTest(t, stateDir, childID)
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatalf("reindex the child archive: %v", err)
	}
}

// requireSavedACPChildCapabilities pins that one child archive carries only
// what the hub can carry out for a saved ACP thread and never asks the client
// for a native resume.
func requireSavedACPChildCapabilities(t *testing.T, label string, thread appwire.Thread) {
	t.Helper()
	if thread.Evener.Harness != "fixture" {
		t.Fatalf("%s harness = %q, want the archived ACP harness", label, thread.Evener.Harness)
	}
	if thread.Evener.ResumeRequired {
		t.Fatalf("%s requires a native resume, want saved-ACP capabilities: %+v", label, thread.Evener)
	}
	if thread.Evener.Capabilities != savedACPCapabilities() {
		t.Fatalf("%s capabilities = %+v, want %+v", label, thread.Evener.Capabilities, savedACPCapabilities())
	}
	if thread.Evener.Capabilities.ForkFromTurn {
		t.Fatalf("%s advertises a native fork: %+v", label, thread.Evener.Capabilities)
	}
}

// TestSavedACPChildArchiveListAdvertisesSavedCapabilities pins the list
// projection of an archived delegation child.
func TestSavedACPChildArchiveListAdvertisesSavedCapabilities(t *testing.T) {
	cfg, _, childID, _ := savedACPChildThread(t)
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	list, err := client.ThreadList(t.Context(), appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil {
		t.Fatalf("thread/list: %v", err)
	}
	var listed *appwire.Thread
	for index := range list.Data {
		if list.Data[index].ID == childID {
			listed = &list.Data[index]
		}
	}
	if listed == nil {
		t.Fatalf("archived child %s is missing from the list: %+v", childID, list.Data)
	}
	requireSavedACPChildCapabilities(t, "list row", *listed)
}

// TestSavedACPChildArchiveReadAdvertisesSavedCapabilities pins the read
// projection of an archived delegation child.
func TestSavedACPChildArchiveReadAdvertisesSavedCapabilities(t *testing.T) {
	cfg, _, childID, _ := savedACPChildThread(t)
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + childID})
	if err != nil {
		t.Fatalf("thread/read of the archived child: %v", err)
	}
	requireSavedACPChildCapabilities(t, "read row", read.Thread)
	if len(read.Thread.Turns) != 0 {
		t.Fatalf("archived child read carries %d turn(s), want none", len(read.Thread.Turns))
	}
}

// TestHubThreadListKeepsLiveACPChildCapabilities pins that the merge of a live
// child alias with its saved archive does not overwrite the live row with the
// archive's resume story: the parent daemon still runs the child.
func TestHubThreadListKeepsLiveACPChildCapabilities(t *testing.T) {
	cfg, rootID, childID, _ := savedACPChildThread(t)
	cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry: rendezvous.Entry{
			PID:       1,
			SourceID:  "local",
			ThreadID:  rootID,
			SessionID: rootID,
			Protocol:  appwire.ProtocolVersion,
		},
		SessionID:             rootID,
		Status:                appwire.ThreadStatusIdle,
		RunningSubagentIDs:    []string{childID},
		RunningSubagentStates: map[string]string{childID: appwire.ThreadStatusActive},
	})

	list, err := hubThreadList(t.Context(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	var live *appwire.Thread
	for index := range list.Data {
		if list.Data[index].ID == childID {
			live = &list.Data[index]
		}
	}
	if live == nil {
		t.Fatalf("live child %s is missing from the list: %+v", childID, list.Data)
	}
	if live.Evener.Kind != "subagent" {
		t.Fatalf("live child kind = %q, want the live alias kind", live.Evener.Kind)
	}
	if live.Evener.ResumeRequired {
		t.Fatalf("live child requires a resume while its owner runs it: %+v", live.Evener)
	}
	if live.Evener.Capabilities != (appwire.ThreadCapabilities{}) {
		t.Fatalf("live child capabilities = %+v, want the live alias set untouched", live.Evener.Capabilities)
	}
}

// TestACPRelayChildGaveUpCarriesSavedCapabilities pins the two frames a relay
// publishes for a child whose connection is gone: the synthesized idle status
// and the daemon's own close. Both carry the saved-ACP set, never a native
// fork.
func TestACPRelayChildGaveUpCarriesSavedCapabilities(t *testing.T) {
	const childID = "02wMz5Txv2enqVTitaig6F"
	thread := appwire.Thread{
		ID:        childID,
		SessionID: childID,
		Source:    "local",
		Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
		Evener: appwire.EvenerThread{
			Ref:          "local:" + childID,
			Harness:      "fixture",
			Kind:         "subagent",
			Capabilities: appwire.ThreadCapabilities{ForkFromTurn: true, PageBefore: true},
		},
	}
	gaveUp := relayGaveUpCapabilities(hubcore.WebConfig{}, "local:"+childID, thread)
	if gaveUp == nil || *gaveUp != savedACPCapabilities() {
		t.Fatalf("relay gave-up capabilities = %+v, want %+v", gaveUp, savedACPCapabilities())
	}

	stamped := stampStatusCapabilities(appwire.Notification{
		Method: appwire.NotifyThreadStatusChanged,
		Params: testRawJSON(t, appwire.ThreadStatusChangedParams{
			ThreadID: childID,
			Ref:      thread.Evener.Ref,
			Status:   appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
		}),
	}, relayCapabilityAnswers{foreignOwner: true, pageBefore: true})
	var changed appwire.ThreadStatusChangedParams
	if err := json.Unmarshal(stamped.Params, &changed); err != nil {
		t.Fatalf("decode the stamped close: %v", err)
	}
	if changed.Capabilities == nil || *changed.Capabilities != savedACPCapabilities() {
		t.Fatalf("closed child capabilities = %+v, want %+v", changed.Capabilities, savedACPCapabilities())
	}
}

// TestSavedACPSubagentResumeRefusals pins that neither resume entry point can
// launch a native daemon for a delegated ACP child archive: the child has no
// vendor session of its own to restore, so the answer is a typed refusal.
func TestSavedACPSubagentResumeRefusals(t *testing.T) {
	t.Run("automatic resume", func(t *testing.T) {
		cfg, _, childID := savedACPChildResumeConfig(t)
		_, err := resumeThreadLocked(t.Context(), cfg, newHubSourceRegistry(cfg), appwire.ThreadResumeParams{Ref: localAppRef(childID)})
		requireInvalidParamsRefusal(t, "automatic resume", err)
	})
	t.Run("explicit resume", func(t *testing.T) {
		cfg, _, childID := savedACPChildResumeConfig(t)
		_, err := hubThreadResume(t.Context(), cfg, newHubSourceRegistry(cfg), appwire.ThreadResumeParams{Ref: localAppRef(childID)})
		requireInvalidParamsRefusal(t, "explicit resume", err)
	})
}

// savedACPChildResumeConfig builds the archived child with a spawner that must
// never start a daemon, so a launch refusal is the only way out.
func savedACPChildResumeConfig(t *testing.T) (hubcore.WebConfig, string, string) {
	t.Helper()
	cfg, rootID, childID, _ := savedACPChildThread(t)
	cfg.Spawner = &HubSpawner{EvenerBinary: filepath.Join(t.TempDir(), "must-not-spawn"), RunDir: cfg.RunDir}
	return cfg, rootID, childID
}

// requireInvalidParamsRefusal pins one typed resume refusal.
func requireInvalidParamsRefusal(t *testing.T, label string, err error) {
	t.Helper()
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("%s of the archived child answered %v, want a typed refusal", label, err)
	}
	if wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("%s of the archived child code = %d (%v), want %d", label, wire.Code, err, appwire.CodeInvalidParams)
	}
}

// preSpawnCrashACPChild records one delegated ACP child the root never got to
// spawn: the journal holds its creation descriptor, and no child session files
// exist yet. That is the state a restart reconciles from.
func preSpawnCrashACPChild(t *testing.T) (cfg hubcore.WebConfig, rootID, childID, cwd string) {
	t.Helper()
	cfg, rootID, cwd = savedACPThread(t)
	entry, ok := cfg.Past.Find(rootID)
	if !ok {
		t.Fatal("root archive is not indexed")
	}
	childID = identifier.MustNewSessionID()
	writeACPDelegateJournal(t, entry.StateDir, rootID, childID, "dlg-child")
	if _, err := os.Stat(schema.SessionTranscriptPath(entry.StateDir, childID)); !os.IsNotExist(err) {
		t.Fatalf("pre-spawn-crash child already has a transcript: %v", err)
	}
	return cfg, rootID, childID, cwd
}

// requireDelegateRow pins the one delegate row a parent read carries.
func requireDelegateRow(t *testing.T, thread appwire.Thread, delegateID string) {
	t.Helper()
	if thread.Evener.Diagnostics == nil {
		t.Fatalf("parent read carries no delegate diagnostics for %s: %+v", delegateID, thread.Evener)
	}
	found := 0
	for _, delegate := range thread.Evener.Diagnostics.Delegates {
		if delegate.DelegateID == delegateID {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("parent read carries %d row(s) for %s, want exactly 1: %+v", found, delegateID, thread.Evener.Diagnostics.Delegates)
	}
}

// TestSavedACPParentColdReadToleratesPreSpawnCrashChild pins that a parent
// whose delegated ACP child crashed before its session was created still reads
// cold: the missing child transcript is the expected shape, not a read failure.
func TestSavedACPParentColdReadToleratesPreSpawnCrashChild(t *testing.T) {
	cfg, rootID, childID, _ := preSpawnCrashACPChild(t)
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: localAppRef(rootID)})
	if err != nil {
		t.Fatalf("cold read of the parent whose ACP child crashed before spawn: %v", err)
	}
	requireDelegateRow(t, read.Thread, "dlg-child")
	if got := read.Thread.Evener.Diagnostics.Delegates[0].ChildRef; got != "local:"+childID {
		t.Fatalf("pre-spawn-crash delegate child ref = %q, want %q", got, "local:"+childID)
	}
}

// TestSavedACPColdReadReconciledPreSpawnCrashChild pins the child side: once the
// restart has reconciled the archive, the child's own ref reads as an empty
// saved ACP transcript instead of a native one to resume.
func TestSavedACPColdReadReconciledPreSpawnCrashChild(t *testing.T) {
	cfg, rootID, childID, cwd := preSpawnCrashACPChild(t)
	entry, ok := cfg.Past.Find(rootID)
	if !ok {
		t.Fatal("root archive is not indexed")
	}
	archiveACPChild(t, cfg, entry.StateDir, rootID, childID, cwd)

	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + childID, IncludeTurns: true})
	if err != nil {
		t.Fatalf("cold read of the reconciled child ref: %v", err)
	}
	if len(read.Thread.Turns) != 0 {
		t.Fatalf("reconciled child read carries %d turn(s), want none: %+v", len(read.Thread.Turns), read.Thread.Turns)
	}
	if read.Thread.Evener.ResumeRequired {
		t.Fatalf("reconciled child requires a native resume: %+v", read.Thread.Evener)
	}
	if read.Thread.Evener.Capabilities != savedACPCapabilities() {
		t.Fatalf("reconciled child capabilities = %+v, want %+v", read.Thread.Evener.Capabilities, savedACPCapabilities())
	}
}

// metaLessACPChildProject is a project whose crashed ACP root has one delegated
// child that crashed before its session files were written: the journal names
// the child and the child's vendor group is still claimed, but no meta.json
// exists for it.
type metaLessACPChildProject struct {
	root      string
	stateDir  string
	project   identifier.Project
	parentID  string
	childID   string
	child     *vendorProcess
	unrelated string
	lively    *vendorProcess
}

func buildMetaLessACPChildProject(t *testing.T) metaLessACPChildProject {
	t.Helper()
	root := t.TempDir()
	projectDir := filepath.Join(root, "work")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "projects", project.ID)
	parentID := writeACPRoot(t, stateDir, projectDir)
	childID := identifier.MustNewSessionID()
	writeACPDelegateJournal(t, stateDir, parentID, childID, "dlg-child")
	if _, err := os.Stat(schema.SessionMetaPath(stateDir, childID)); !os.IsNotExist(err) {
		t.Fatalf("fixture child already has metadata: %v", err)
	}
	childVendor := startVendorGroupTestProcess(t)
	saveTestVendorGroup(t, stateDir, childID, childVendor)

	// An unrelated live daemon keeps the roster from establishing global
	// absence, so a meta-less session cannot be treated as unowned merely
	// because the roster has no row for it.
	unrelatedID := identifier.MustNewSessionID()
	unrelatedVendor := startVendorGroupTestProcess(t)
	return metaLessACPChildProject{
		root: root, stateDir: stateDir, project: project,
		parentID: parentID, childID: childID, child: childVendor,
		unrelated: unrelatedID, lively: unrelatedVendor,
	}
}

func (p metaLessACPChildProject) cfg(t *testing.T) hubcore.WebConfig {
	t.Helper()
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{PID: 4242, SessionID: p.parentID, StateDir: p.stateDir, Crashed: true},
		hubcore.LiveEntry{PID: 4243, SessionID: p.unrelated, StateDir: t.TempDir(), Protocol: appwire.ProtocolVersion},
	)
	return hubcore.WebConfig{
		HubStateRoot: p.root,
		StateDir:     p.root,
		RunDir:       t.TempDir(),
		Past:         newRebuiltPastIndex(t, filepath.Join(p.root, "projects", "*")),
		Roster:       roster,
	}
}

// requireMetaLessChildReaped pins the child's vendor group ended and its claim
// retired, which only a delete that discovered the journal child can do.
func requireMetaLessChildReaped(t *testing.T, fixture metaLessACPChildProject) {
	t.Helper()
	requireVendorGroupEnded(t, fixture.stateDir, fixture.childID, fixture.child)
	if !fixture.lively.alive() {
		t.Fatal("deleting the project signaled the unrelated live daemon's vendor group")
	}
	if _, err := os.Stat(filepath.Join(fixture.stateDir, "sessions", fixture.childID)); !os.IsNotExist(err) {
		t.Fatalf("meta-less child's session directory survived the delete: %v", err)
	}
}

// TestProjectDeleteDiscoversMetaLessACPChild pins the fresh whole-project path:
// a crashed ACP root's meta-less pre-spawn-crash child is discovered through
// agent.SessionOwnedDelegateIDs, ownership-checked as an offline parent's
// child even while an unrelated daemon runs, and its vendor group is reaped.
func TestProjectDeleteDiscoversMetaLessACPChild(t *testing.T) {
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	fixture := buildMetaLessACPChildProject(t)
	web := NewWebServer(fixture.cfg(t))

	response, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        fixture.project.ID,
		WorkingDir: fixture.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("project delete with a meta-less ACP child: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("project delete skipped %+v, want the meta-less child removed", response.Skipped)
	}
	requireMetaLessChildReaped(t, fixture)
	if state, ok := web.cfg.DeletionStore.TargetState(localAppRef(fixture.childID), fixture.childID); !ok || state != hubcore.DeletionStateDeleted {
		t.Fatalf("meta-less child target state = %q, %v; want deleted", state, ok)
	}
	if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, fixture.parentID)); !os.IsNotExist(err) {
		t.Fatalf("crashed ACP root metadata survived the delete: %v", err)
	}
}

func TestProjectDeleteRetriesSkippedMetaLessACPChild(t *testing.T) {
	fixture := buildMetaLessACPChildProject(t)
	independent := writeACPRoot(t, fixture.stateDir, fixture.project.CanonicalPath)
	lock := filepath.Join(schema.SessionsDir(fixture.stateDir), "."+fixture.childID+".history-lock")
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(fixture.cfg(t))
	params := appwire.ProjectDeleteParams{Key: fixture.project.ID, WorkingDir: fixture.project.CanonicalPath}
	first, err := dispatchProjectDelete(t, web, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Deleted) != 1 || first.Deleted[0] != independent || len(first.Skipped) != 2 {
		t.Errorf("deleted %v, skipped %v; want only %s deleted", first.Deleted, first.Skipped, independent)
	}
	requireVendorGroupLive(t, fixture.stateDir, fixture.childID, fixture.child)
	if _, err := os.Stat(schema.SessionDelegateJournalPath(fixture.stateDir, fixture.parentID)); err != nil {
		t.Errorf("lost the only record of the skipped child: %v", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	retry, err := dispatchProjectDelete(t, web, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(retry.Deleted) != 2 || len(retry.Skipped) != 0 {
		t.Fatalf("retry deleted %v, skipped %v, child alive: %t", retry.Deleted, retry.Skipped, fixture.child.alive())
	}
	requireMetaLessChildReaped(t, fixture)
	if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, fixture.parentID)); !os.IsNotExist(err) {
		t.Fatalf("crashed ACP root metadata survived the retry: %v", err)
	}
}

// TestSessionDeleteMetaLessACPChild pins the single-session ownership path: a
// pre-spawn-crash child of a crashed ACP root is deletable even though its own
// metadata never existed and an unrelated daemon keeps the roster non-empty.
func TestSessionDeleteMetaLessACPChild(t *testing.T) {
	fixture := buildMetaLessACPChildProject(t)
	web := NewWebServer(fixture.cfg(t))

	response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(fixture.childID)})
	if err != nil {
		t.Fatalf("delete meta-less ACP child: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("meta-less child delete skipped %+v, want it accepted", response.Skipped)
	}
	requireMetaLessChildReaped(t, fixture)
	if state, ok := web.cfg.DeletionStore.TargetState(localAppRef(fixture.childID), fixture.childID); !ok || state != hubcore.DeletionStateDeleted {
		t.Fatalf("meta-less child target state = %q, %v; want deleted", state, ok)
	}
}

// TestProjectDeleteResumeOwnsMetaLessACPChild pins the resume ownership path
// (acquireProjectDeletionCandidates' shared acquirer): a committed project
// generation naming the meta-less child resumes and completes instead of
// refusing the child for missing ownership metadata.
func TestProjectDeleteResumeOwnsMetaLessACPChild(t *testing.T) {
	fixture := buildMetaLessACPChildProject(t)
	web := NewWebServer(fixture.cfg(t))

	// Build the web server before committing the generation so startup
	// recovery does not resume it; this test drives the delete request's own
	// resume path.
	targets := []hubcore.DeletionTarget{
		{Ref: localAppRef(fixture.parentID), ThreadID: fixture.parentID},
		{Ref: localAppRef(fixture.childID), ThreadID: fixture.childID},
	}
	if _, err := web.cfg.DeletionStore.BeginProject(fixture.project.ID, targets, true); err != nil {
		t.Fatalf("commit the project deletion fence: %v", err)
	}

	response, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        fixture.project.ID,
		WorkingDir: fixture.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("resume project delete with a meta-less ACP child: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("resumed project delete skipped %+v, want the meta-less child removed", response.Skipped)
	}
	requireMetaLessChildReaped(t, fixture)
	if state, ok := web.cfg.DeletionStore.TargetState(localAppRef(fixture.childID), fixture.childID); !ok || state != hubcore.DeletionStateDeleted {
		t.Fatalf("meta-less child target state = %q, %v; want deleted", state, ok)
	}
}

// TestProjectSessionOwnershipAcceptsMetaLessACPChild pins the ownership
// boundary both whole-project paths call: a meta-less child whose ACP parent is
// a confirmed-offline crash marker, with an unrelated daemon live on the hub,
// is an unowned target rather than an unreadable one.
func TestProjectSessionOwnershipAcceptsMetaLessACPChild(t *testing.T) {
	fixture := buildMetaLessACPChildProject(t)
	cfg := fixture.cfg(t)
	live, err := projectSessionOwnership(t.Context(), cfg, fixture.childID)
	if err != nil {
		t.Fatalf("ownership of a meta-less ACP child of a crashed parent = %v, want an unowned target", err)
	}
	if live {
		t.Fatal("a meta-less ACP child of a crashed parent read as live")
	}
}

func TestACPSpawnTimeoutEndsStalledHarness(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the detached worker")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	home := t.TempDir()
	state := filepath.Join(home, "state", "evener")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	hubExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The spawner builds the worker's environment from this process, so the
	// fixture state root and the harness's hang mode must live here too.
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("TMPDIR", home)
	t.Setenv("EVENER_OFFLINE", "1")
	t.Setenv("EVENER_HUB_TOKEN", "token")
	trace := filepath.Join(home, "stalled-trace")
	t.Setenv("PROBE_TRACE", trace)
	t.Setenv("PROBE_MODE", "hang")
	profile := fmt.Sprintf("[[harness]]\nid='probe'\ncommand=%q\nargs=['-test.run=^TestHarnessProbePeer$','--','harness-probe-peer']\nenv=['PROBE_TRACE','PROBE_MODE']\n", hubExe)
	if err := os.WriteFile(filepath.Join(state, "acp-harnesses.toml"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.SpawnTimeout = 3 * time.Second
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: filepath.Join(state, "run")}
	if _, err := spawner.Spawn(t.Context(), hubcore.SpawnRequest{ACPHarness: "probe", StateDir: state, WorkingDir: home}); err == nil {
		t.Fatal("stalled harness start succeeded")
	}
	var harness int
	testwait.Until(t, "stalled harness to record its pid", func() bool {
		data, err := os.ReadFile(trace)
		if err != nil {
			return false
		}
		fields := strings.Fields(string(data))
		if len(fields) < 1 {
			return false
		}
		harness, err = strconv.Atoi(fields[0])
		return err == nil && harness > 0
	})
	t.Cleanup(func() {
		if harness > 0 {
			procgroup.Kill(harness)
		}
	})
	// The failed spawn must not leave the stalled harness running in the
	// workspace: the worker's own teardown ends its process group.
	testwait.Until(t, "stalled harness to end with the failed spawn", func() bool {
		proc, err := os.FindProcess(harness)
		if err != nil {
			return true
		}
		return proc.Signal(syscall.Signal(0)) != nil
	})
}

func TestACPHubRestartReattachesOwner(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the hub and detached worker")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	peer := daemonRetirementHelperBinary(t)
	home := t.TempDir()
	state := filepath.Join(home, "state", "evener")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(home, "acp-fixture")
	if err := os.Symlink(peer, installed); err != nil {
		t.Fatal(err)
	}
	profile := fmt.Sprintf("[[harness]]\nid='fixture'\ncommand=%q\nargs=['-test.run=^TestServeACPWirePeer$','--','acp-wire-resumable-peer']\n", installed)
	if err := os.WriteFile(filepath.Join(state, "acp-harnesses.toml"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	env := append(tutorialChildEnvironment(t, home), "PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR="+t.TempDir())
	stack := startHubStackWithOptions(t, "", "", bin, hubStackOptions{ChildEnv: env})
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	const text = "acp-hub-restart"
	params := appwire.ThreadStartParams{Harness: "fixture", CWD: stack.workDir, ClientMutationID: "first-prompt", Input: []appwire.InputItem{{Type: "text", Text: text}}}
	checkACPStartBeforeSignIn(ctx, t, client, state, params)
	start := func() appwire.ThreadStartResponse {
		t.Helper()
		resp, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, params)
		if err != nil {
			t.Fatalf("thread/start: %v", err)
		}
		return resp
	}
	first := start()
	ref, owner := first.Thread.Evener.Ref, first.Thread.Evener.InstanceID
	if ref == "" || owner == "" || first.Turn.ID == "" || first.Disposition != appwire.MutationDispositionApplied || first.ClientMutationID != params.ClientMutationID {
		t.Fatalf("first receipt: ref=%q owner=%q turn=%q disposition=%q key=%q", ref, owner, first.Turn.ID, first.Disposition, first.ClientMutationID)
	}
	workerPID := func(t *testing.T) int {
		t.Helper()
		rvs, err := rendezvous.ListStrict(filepath.Join(state, "run"))
		if err != nil || len(rvs) != 1 {
			t.Fatalf("expected one isolated rendezvous, got %d: %v", len(rvs), err)
		}
		if rv := rvs[0]; rv.PID <= 0 || rv.InstanceID != owner || rv.WorkspaceRef != ref {
			t.Fatalf("unexpected rendezvous pid=%d instance=%q ref=%q", rv.PID, rv.InstanceID, rv.WorkspaceRef)
		}
		return rvs[0].PID
	}
	pid := workerPID(t)
	awaitEcho := func(t *testing.T, turnID, prompt string) {
		t.Helper()
		testwait.Until(t, "live owner serving completed ACP echo", func() bool {
			r, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
			if err != nil || r.Thread.Evener.InstanceID != owner || !r.Thread.Evener.Capabilities.Send {
				return false
			}
			for _, turn := range r.Thread.Turns {
				if turn.ID == turnID && turn.Status == "completed" {
					for _, item := range turn.Items {
						if item.Text == "echo:"+prompt {
							return true
						}
					}
				}
			}
			return false
		})
	}
	awaitEcho(t, first.Turn.ID, text)
	const permission = "permission"
	if _, err := client.TurnStart(ctx, appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "second-prompt", Input: []appwire.InputItem{{Type: "text", Text: permission}}}); err != nil {
		t.Fatalf("start permission turn: %v", err)
	}
	marker := filepath.Join(stack.workDir, "tool-marker")
	pending := func() appwire.ACPPermission {
		t.Helper()
		var card appwire.ACPPermission
		testwait.Until(t, "unanswered vendor permission on the surviving owner", func() bool {
			row, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
			cards := row.Thread.Evener.PendingACPPermissions
			if err != nil || row.Thread.Evener.InstanceID != owner || len(cards) != 1 {
				return false
			}
			card = cards[0]
			return card.RequestID != ""
		})
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("vendor marker before decision: %v", err)
		}
		return card
	}
	offer := pending()
	const approve = "only-once-72"
	if !slices.ContainsFunc(offer.Options, func(o appwire.ACPPermissionOption) bool { return o.OptionID == approve }) {
		t.Fatalf("vendor did not offer %q: %+v", approve, offer.Options)
	}
	if err := daemonRetirementKillPID(stack.pid); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "old hub listener closed", func() bool {
		conn, err := net.DialTimeout("tcp", stack.addr, time.Second)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	})
	log, err := os.Create(filepath.Join(home, "restart.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	hub := exec.Command(bin, "hub", "--addr", "127.0.0.1:0", "--evener", bin)
	hub.Env, hub.Stdout, hub.Stderr = env, log, log
	if err := hub.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopProcessGracefully(hub) })
	stack.addr = awaitHubListening(t, log.Name())
	client = stack.dialRPC(ctx, t)
	if got := pending(); got.RequestID != offer.RequestID || !slices.Equal(got.Options, offer.Options) {
		t.Fatalf("restarted hub changed pending permission: before=%+v after=%+v", offer, got)
	}
	checkACPPermissionNavigation(ctx, t, client, ref, owner, appwire.ThreadStatusActive, true)
	answer := func() error {
		return client.Request(ctx, appwire.MethodEvenerACPPermissionResolve, appwire.ACPPermissionResolveParams{Ref: ref, RequestID: offer.RequestID, OptionID: approve}, nil)
	}
	if err := answer(); err != nil {
		t.Fatalf("resolve surviving permission: %v", err)
	}
	var wire appwire.WireError
	if err := answer(); !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("expected duplicate permission conflict, got %v", err)
	}
	testwait.Until(t, "approved vendor wrote its marker", func() bool {
		b, err := os.ReadFile(marker)
		return err == nil && string(b) == "from-vendor"
	})
	checkACPPermissionNavigation(ctx, t, client, ref, owner, appwire.ThreadStatusIdle, false)
	awaitEcho(t, first.Turn.ID, text)
	replay := start()
	if replay.Disposition != appwire.MutationDispositionReplayed || replay.ClientMutationID != params.ClientMutationID || replay.Thread.Evener.Ref != ref || replay.Thread.Evener.InstanceID != owner || replay.Turn.ID != first.Turn.ID || workerPID(t) != pid {
		t.Fatalf("restart changed receipt or owner: ref=%q instance=%q turn=%q disposition=%q key=%q", replay.Thread.Evener.Ref, replay.Thread.Evener.InstanceID, replay.Turn.ID, replay.Disposition, replay.ClientMutationID)
	}
	count, err := os.ReadFile(filepath.Join(stack.workDir, "prompt-count"))
	if err != nil || string(count) != text+"\n"+permission+"\n" {
		t.Fatalf("vendor dispatches = %q: %v", count, err)
	}
	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
		t.Fatalf("shutting down the surviving worker via the replacement hub: %v", err)
	}
	t.Run("restore the missing harness and retry the saved thread", func(t *testing.T) {
		testwait.Until(t, "old owner retired", func() bool {
			entries, err := rendezvous.ListStrict(filepath.Join(state, "run"))
			return err == nil && len(entries) == 0
		})
		if err := os.Remove(installed); err != nil {
			t.Fatal(err)
		}
		resume := func() (appwire.ThreadResumeResponse, error) {
			return clientRequest[appwire.ThreadResumeResponse](ctx, client, appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref})
		}
		result, err := resume()
		if err == nil {
			_ = client.ThreadShutdown(ctx, appwire.ThreadShutdownParams{Ref: ref})
			t.Fatalf("missing executable acquired owner %q, send=%t", result.Thread.Evener.InstanceID, result.Thread.Evener.Capabilities.Send)
		}
		assertWireCode(t, err, appwire.CodeUnavailable)
		entries, err := rendezvous.ListStrict(filepath.Join(state, "run"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("owners after refused resume: %d, err=%v", len(entries), err)
		}
		saved, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
		if err != nil || !saved.Thread.Evener.ResumeRequired || saved.Thread.Evener.Harness != "fixture" || len(saved.Thread.Turns) != 2 {
			t.Fatalf("saved history: resume=%t harness=%q turns=%d err=%v", saved.Thread.Evener.ResumeRequired, saved.Thread.Evener.Harness, len(saved.Thread.Turns), err)
		}
		if err := os.Symlink(peer, installed); err != nil {
			t.Fatal(err)
		}
		// This installation will resume the saved vendor session but refuse a new one.
		if err := os.WriteFile(filepath.Join(stack.workDir, "session-new-error.json"), []byte(`{"code":-32603,"message":"fixture"}`), 0600); err != nil {
			t.Fatal(err)
		}
		result, err = resume()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := client.ThreadShutdown(ctx, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
				t.Error(err)
			}
		}()
		got := result.Thread.Evener
		if got.Ref != ref || got.InstanceID != owner || !got.Capabilities.Send || got.ResumeRequired || workerPID(t) == pid {
			t.Fatalf("reinstalled harness: ref=%q instance=%q send=%t resume=%t", got.Ref, got.InstanceID, got.Capabilities.Send, got.ResumeRequired)
		}
		const next = "after-reinstall"
		third, err := client.TurnStart(ctx, appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: got.InstanceID, ClientMutationID: "third-prompt", Input: []appwire.InputItem{{Type: "text", Text: next}}})
		if err != nil {
			t.Fatal(err)
		}
		awaitEcho(t, third.Turn.ID, next)
		if b, err := os.ReadFile(filepath.Join(stack.workDir, "prompt-count")); err != nil || string(b) != string(count)+next+"\n" {
			t.Fatalf("vendor dispatches after reinstall: %q, err=%v", b, err)
		}
	})
}

func checkACPPermissionNavigation(ctx context.Context, t *testing.T, client *appwire.Client, ref, owner, state string, pending bool) {
	t.Helper()
	type resource struct {
		Metadata hubapi.NavigationManifest `json:"metadata"`
		Entities []struct {
			Value hubapi.NavigationSessionSummary `json:"value"`
		} `json:"entities"`
	}
	read := func(kind, section string) resource {
		t.Helper()
		resp, err := appwiretest.NavigationRead(ctx, client, appwire.NavigationReadParams{RepresentationVersion: 3, Resource: kind, Section: section})
		if err != nil {
			t.Fatal(err)
		}
		var data resource
		if err := json.Unmarshal(resp.Data, &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	var live hubapi.NavigationSessionSummary
	testwait.UntilSeen(t, "live ACP navigation row in "+state, func() (bool, string) {
		for _, entity := range read("section", "live").Entities {
			if row := entity.Value; row.Ref == ref {
				live = row
				return row.Live && row.State == state, row.State
			}
		}
		return false, "session absent"
	})
	needsYou := read("section", "needs_you").Entities
	count := read("manifest", "").Metadata.AttentionSummary.NeedsYou
	if pending {
		if count != 1 || len(needsYou) != 1 || needsYou[0].Value.Ref != ref || !needsYou[0].Value.ApprovalPending {
			t.Fatalf("waiting ACP owner: needs-you count=%d rows=%+v", count, needsYou)
		}
	} else if count != 0 || len(needsYou) != 0 {
		t.Fatalf("answered ACP owner: needs-you count=%d rows=%+v", count, needsYou)
	}
	peer := appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) { return client, nil })
	listed, err := peer.ListThreads(ctx, appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil || len(listed.Data) != 1 {
		t.Fatalf("connected list: rows=%d err=%v", len(listed.Data), err)
	}
	row := listed.Data[0]
	if row.Source != "peer" || row.Evener.InstanceID != owner || row.Status.Type != state || len(row.Evener.PendingACPPermissions) != 0 || len(row.Evener.PendingEscalations) != 0 {
		t.Fatalf("connected owner: source=%s instance=%s status=%s acp=%d native=%d", row.Source, row.Evener.InstanceID, row.Status.Type, len(row.Evener.PendingACPPermissions), len(row.Evener.PendingEscalations))
	}
	projection := remoteNavigationProjection(t, listed.Data)
	for _, s := range []hubapi.NavigationSessionSummary{live, navigationProjectedSummary(t, projection, row.Evener.Ref)} {
		if !s.Live || s.State != state || s.ApprovalPending != pending || s.AskPending || s.Question != nil || s.ApprovalTool != "" || s.ApprovalTarget != "" {
			t.Fatalf("ACP row %s: state=%s approval_pending=%t ask_pending=%t question=%v tool=%q target=%q; want approval_pending=%t alone", s.Ref, s.State, s.ApprovalPending, s.AskPending, s.Question, s.ApprovalTool, s.ApprovalTarget, pending)
		}
	}
	remoteCount, remoteRows := projection.Manifest().AttentionSummary.NeedsYou, projection.NeedsYouPage(0, 1).Sessions
	if slices.Contains(row.Status.ActiveFlags, "waitingOnApproval") != pending || remoteCount != count || len(remoteRows) != len(needsYou) {
		t.Fatalf("connected owner: flags=%v needs-you count=%d rows=%d; want pending=%t", row.Status.ActiveFlags, remoteCount, len(remoteRows), pending)
	}
}

// The caller retries the identical start after the host signs in, then replays
// it after a hub restart. Only the typed refusal may release that key.
func checkACPStartBeforeSignIn(ctx context.Context, t *testing.T, client *appwire.Client, state string, params appwire.ThreadStartParams) {
	t.Helper()
	const genericKey = "ambiguous-start"
	// The first start's harness exits after receiving session/new without
	// answering, so a session may exist and the outcome is unknown. The second
	// is answered with a refusal, which created no session.
	for _, tc := range []struct {
		peerFile    string
		peerContent string
		wireCode    int
		key         string
		outcome     appwire.MutationOutcome
		disposition appwire.RetryDisposition
	}{
		{"session-new-exit", "1", appwire.CodeInternalError, genericKey, appwire.MutationOutcomeUnknown, appwire.RetryDispositionBlocked},
		{"session-new-error.json", `{"code":-32000,"message":"fixture"}`, appwire.CodeUnavailable, params.ClientMutationID, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionNone},
	} {
		steer := filepath.Join(params.CWD, tc.peerFile)
		if err := os.WriteFile(steer, []byte(tc.peerContent), 0600); err != nil {
			t.Fatal(err)
		}
		request := params
		request.ClientMutationID = tc.key
		_, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, request)
		wire, data := wireErrorData(t, err)
		if wire.Code != tc.wireCode || data.ClientMutationID != tc.key || data.MutationOutcome != tc.outcome || data.RetryDisposition != tc.disposition {
			t.Fatalf("ACP start with %s: wire code=%d data=%+v", tc.peerFile, wire.Code, data)
		}
		if err := os.Remove(steer); err != nil {
			t.Fatal(err)
		}
	}
	owners, err := rendezvous.ListStrict(filepath.Join(state, "run"))
	if err != nil || len(owners) != 0 {
		t.Fatalf("owners after refusal: count=%d err=%v", len(owners), err)
	}
	raw, err := os.ReadFile(filepath.Join(state, "creations", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var journal struct{ Records []hubcore.CreationRecord }
	if err := json.Unmarshal(raw, &journal); err != nil {
		t.Fatal(err)
	}
	if len(journal.Records) != 1 || journal.Records[0].ClientMutationID != genericKey || journal.Records[0].State != hubcore.CreationStateUncertain {
		t.Fatalf("creation records after refusals: %+v", journal.Records)
	}
}
