package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestDelegateResourceBootstrap_RootOwnsOneController(t *testing.T) {
	t.Parallel()
	sess, _, _ := newDelegateResourceBootstrapSession(t)

	if pointer := delegateControllerPointer(t, sess); pointer == 0 {
		t.Fatal("root delegate controller is nil")
	}
}

func TestDelegateResourceBootstrap_ChildInheritsControllerAndStableOwnerID(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	rootController := delegateControllerPointer(t, root)

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "report the result",
		DelegationAllowance: new(0),
	})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	children := root.subagents.sessions()
	if len(children) != 1 {
		t.Fatalf("tracked child count = %d, want 1", len(children))
	}
	child := children[0]
	if got := delegateControllerPointer(t, child); got != rootController {
		t.Fatalf("child controller pointer = %#x, want root pointer %#x", got, rootController)
	}
	if got := delegateOwnerID(t, child); got != result.DelegateID {
		t.Fatalf("child stable owner ID = %q, want %q", got, result.DelegateID)
	}
}

// Old delegate lifecycle rows and watches addressed through legacy delegate jobs
// are left in the journal and ignored: the session starts, reports the
// ignored state, and goes on to create stable delegates.
func TestDelegateResourceBootstrap_LegacyDelegateStateIsIgnoredAndStartupProceeds(t *testing.T) {
	for name, withWatch := range map[string]bool{"lifecycle": false, "watch": true} {
		t.Run(name, func(t *testing.T) {
			meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
			removeDelegateStoreIfPresent(t, stateDir, meta.ID)
			jobPath := filepath.Join(jobsDir(stateDir, meta.ID), "jobs.jsonl")
			rows := []jobstore.Event{{
				Kind:           jobstore.EventJobStarted,
				JobID:          "job_legacy_delegate",
				Type:           jobstore.JobType(jobstore.DelegateResourceType),
				OwnerSessionID: meta.ID,
			}}
			if withWatch {
				rows = append(rows, jobstore.Event{
					Kind:    jobstore.EventWatchRegistered,
					WatchID: "watch_legacy_delegate_job",
					Watch: &jobstore.WatchEvent{
						Generation:       "wg_legacy",
						OwnerSessionID:   meta.ID,
						VisibleSessionID: meta.ID,
						Target:           "job_legacy_delegate",
						SendTo:           meta.ID,
						ConfigHash:       "legacy",
					},
				})
			}
			appendLegacyBootstrapEvents(t, jobPath, rows...)
			wantBytes, err := os.ReadFile(jobPath)
			if err != nil {
				t.Fatal(err)
			}

			restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
			if err != nil {
				t.Fatalf("restore with legacy delegate state must proceed: %v", err)
			}
			gotBytes, err := os.ReadFile(jobPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(gotBytes, wantBytes) {
				t.Fatal("ignoring legacy delegate state rewrote the existing job journal rows")
			}

			// Back to useful operation: the restored root admits a stable delegate.
			result := restored.createDelegate(context.Background(), delegateArgs{
				Task:                "report the result",
				DelegationAllowance: new(0),
			})
			if result.Err != nil {
				t.Fatalf("createDelegate after ignoring legacy state: %v", result.Err)
			}

			var reported bool
			for _, w := range drainWarnings(t, restored) {
				if w.Code == events.WarningCodeLegacyDelegateState {
					reported = true
				}
			}
			if !reported {
				t.Fatal("ignored legacy delegate state was not reported")
			}

			// The retired delegate is not resumed: like any job that did not
			// survive the restart it ends as lost rather than staying running.
			journal, err := jobstore.ReadEvents(jobPath)
			if err != nil {
				t.Fatal(err)
			}
			if legacy := jobstore.Fold(journal)["job_legacy_delegate"]; legacy == nil || legacy.Status == jobstore.StatusRunning {
				t.Fatalf("retired delegate job after restore = %+v, want it ended as lost", legacy)
			}
		})
	}
}

// A retired delegate job is ended as lost without reading its output artifacts,
// so unreadable output metadata left by the old runtime cannot stop a restore.
func TestDelegateResourceBootstrap_RetiredDelegateOutputIsNotRead(t *testing.T) {
	meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
	removeDelegateStoreIfPresent(t, stateDir, meta.ID)
	jobPath := filepath.Join(jobsDir(stateDir, meta.ID), "jobs.jsonl")
	outputPath := filepath.Join(t.TempDir(), "retired.log")
	if err := os.WriteFile(outputPath, []byte("old output"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory where the metadata file belongs cannot be read as one.
	if err := os.Mkdir(outputPath+".meta.json", 0o700); err != nil {
		t.Fatal(err)
	}
	appendLegacyBootstrapEvents(t, jobPath, jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		JobID:          "job_legacy_delegate",
		Type:           jobstore.JobType(jobstore.DelegateResourceType),
		OwnerSessionID: meta.ID,
		OutputPath:     outputPath,
	})

	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore with unreadable retired output: %v", err)
	}
	restored.Close()
}

// A pending watch frame addressed through a retired delegate job is not
// restored into the live delivery set, while a frame on a healthy job still is.
func TestDelegateResourceBootstrap_LegacyWatchFramesAreNotRestored(t *testing.T) {
	meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
	removeDelegateStoreIfPresent(t, stateDir, meta.ID)
	jobPath := filepath.Join(jobsDir(stateDir, meta.ID), "jobs.jsonl")
	frame := func(deliveryID, target string) jobstore.Event {
		return jobstore.Event{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				Key: jobstore.WatchSendKey{
					VisibleSessionID:        meta.ID,
					WatchID:                 "watch_" + target,
					WatchTarget:             target,
					ResolvedWatchedIdentity: target,
					ResolvedSendTo:          watch.Caller,
					WatchGeneration:         "wg_" + target,
				},
				DeliveryID:        deliveryID,
				UpdateSeq:         1,
				Frame:             "saved frame",
				ReceiverSessionID: meta.ID,
				CreatedAt:         time.Unix(10, 0).UTC(),
				UpdatedAt:         time.Unix(10, 0).UTC(),
			},
		}
	}
	appendLegacyBootstrapEvents(t, jobPath,
		jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_legacy_delegate", Type: jobstore.JobType(jobstore.DelegateResourceType), OwnerSessionID: meta.ID},
		jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_shell", Type: jobstore.JobShell, OwnerSessionID: meta.ID},
		frame("delivery_legacy", "job_legacy_delegate"),
		frame("delivery_shell", "job_shell"),
	)

	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer restored.Close()
	var restoredFrames []string
	for _, delivery := range restored.jobManager.pendingWatchSendDeliveries() {
		restoredFrames = append(restoredFrames, delivery.state.DeliveryID)
	}
	if !reflect.DeepEqual(restoredFrames, []string{"delivery_shell"}) {
		t.Fatalf("restored watch frames = %v, want only the healthy job's", restoredFrames)
	}
}

func TestDelegateResourceBootstrap_ShellOnlyAndStableWatchStateOpen(t *testing.T) {
	t.Parallel()
	meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
	removeDelegateStoreIfPresent(t, stateDir, meta.ID)
	jobPath := filepath.Join(jobsDir(stateDir, meta.ID), "jobs.jsonl")
	appendLegacyBootstrapEvents(t, jobPath,
		jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			JobID:          "job_shell",
			Type:           jobstore.JobShell,
			OwnerSessionID: meta.ID,
		},
		jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			WatchID: "watch_shell",
			Watch: &jobstore.WatchEvent{
				Generation:       "wg_shell",
				OwnerSessionID:   meta.ID,
				VisibleSessionID: meta.ID,
				Target:           "job_shell",
				SendTo:           meta.ID,
				ConfigHash:       "stable",
			},
		},
	)

	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore shell-only state: %v", err)
	}
	defer restored.Close()
	if pointer := delegateControllerPointer(t, restored); pointer == 0 {
		t.Fatal("restored root delegate controller is nil")
	}
}

func TestDelegateResourceBootstrap_UnknownStoreVersionFailsClosed(t *testing.T) {
	t.Parallel()
	meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
	path := delegateResourceStorePath(stateDir, meta.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const unknownVersion = "{\"version\":999}\n"
	if err := os.WriteFile(path, []byte(unknownVersion), 0o600); err != nil {
		t.Fatal(err)
	}

	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if restored != nil {
		restored.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "unsupported version 999") {
		t.Fatalf("restore error = %v, want unsupported delegate-store version", err)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != unknownVersion {
		t.Fatalf("unknown-version store changed during failed bootstrap: %q", got)
	}
}

func TestDelegateResourceBootstrap_RestartIsProviderFreeAndLazy(t *testing.T) {
	meta, client, profile, stateDir, workspace, adapter := closedDelegateResourceBootstrapFixture(t)
	path := delegateResourceStorePath(stateDir, meta.ID)
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err != nil {
		t.Fatal(err)
	}
	delegateID := identifier.MustNewDelegateID()
	childID := identifier.MustNewSessionID()
	now := time.Unix(1_700_000_000, 0).UTC()
	_, _, err = store.AppendBatch(state, []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			TS:         now,
			DelegateID: delegateID,
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID:    childID,
				TranscriptRef:     bucketref.RefFor("", childID),
				OwnerSessionID:    meta.ID,
				Task:              "resume lazily",
				AgentType:         "default",
				ResolvedProfileID: "openai",
				ResolvedModel:     "gpt-5.2",
				ToolNameCeiling:   []string{"communicate"},
				Resumable:         true,
			}},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			TS:         now,
			DelegateID: delegateID,
			RunStarted: &delegatestore.RunStarted{
				Generation: 1,
				Trigger:    delegatestore.TriggerInitial,
				StartedAt:  now,
			},
		},
	})
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	childMeta := meta
	childMeta.ID = childID
	childMeta.ParentSessionID = meta.ID
	childMeta.IsSubagent = true
	if err := schema.SaveSessionMeta(stateDir, childMeta); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriter(schema.SessionTranscriptPath(stateDir, childID), transcript.Header{
		SessionID:       childID,
		ParentSessionID: meta.ID,
		Task:            "resume lazily",
		CreatedAt:       now,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		WorkingDir:      workspace,
		Depth:           1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore with open delegate generation: %v", err)
	}
	if pointer := delegateControllerPointer(t, restored); pointer == 0 {
		t.Fatal("restored root delegate controller is nil")
	}
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("provider request count during restore = %d, want 0", got)
	}
	restored.Close()

	events, err := delegatestore.ReadEvents(path)
	if err != nil {
		t.Fatal(err)
	}
	state, err = delegatestore.Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	aggregate := state[delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
		t.Fatalf("reconciled aggregate = %+v, want provider-free idle runtime_lost settlement", aggregate)
	}
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "runtime_lost" {
		t.Fatalf("reconciled outcome = %+v, want failed/runtime_lost", aggregate.LatestOutcome)
	}
}

func TestDelegateResourceBootstrap_WorkingDirEACCESPreservesResumability(t *testing.T) {
	t.Parallel()
	fixture := newIdleDelegateRestoreInputFixture(t)
	testOnly := testConfig{
		delegateRestoreStat: func(path string) (os.FileInfo, error) {
			if filepath.Clean(path) == filepath.Clean(fixture.workingDir) {
				return nil, &os.PathError{Op: "stat", Path: path, Err: syscall.EACCES}
			}
			return os.Stat(path)
		},
	}

	assertOperationalRestoreInputErrorPreservesDelegate(t, fixture, testOnly, syscall.EACCES)
}

func TestDelegateResourceBootstrap_MetadataEACCESPreservesResumability(t *testing.T) {
	t.Parallel()
	fixture := newIdleDelegateRestoreInputFixture(t)
	testOnly := testConfig{
		delegateRestoreReadFile: func(path string) ([]byte, error) {
			if filepath.Clean(path) == filepath.Clean(fixture.metaPath) {
				return nil, &os.PathError{Op: "read", Path: path, Err: syscall.EACCES}
			}
			return os.ReadFile(path)
		},
	}

	assertOperationalRestoreInputErrorPreservesDelegate(t, fixture, testOnly, syscall.EACCES)
}

func TestDelegateResourceBootstrap_TranscriptEIOPreservesResumability(t *testing.T) {
	fixture := newIdleDelegateRestoreInputFixture(t)
	previousOpen := transcriptview.OpenTranscriptFile
	transcriptview.OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
		if filepath.Clean(path) == filepath.Clean(fixture.transcriptPath) {
			return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EIO}
		}
		return previousOpen(path, root)
	}
	t.Cleanup(func() { transcriptview.OpenTranscriptFile = previousOpen })

	assertOperationalRestoreInputErrorPreservesDelegate(t, fixture, testConfig{}, syscall.EIO)
}

type idleDelegateRestoreInputFixture struct {
	meta           schema.SessionMeta
	client         *llm.Client
	profile        *provider.Profile
	stateDir       string
	rootWorkingDir string
	delegateID     string
	storePath      string
	storeBytes     []byte
	workingDir     string
	metaPath       string
	transcriptPath string
}

func newIdleDelegateRestoreInputFixture(t *testing.T) idleDelegateRestoreInputFixture {
	t.Helper()
	meta, client, profile, stateDir, rootWorkingDir, _ := closedDelegateResourceBootstrapFixture(t)
	delegateID := identifier.MustNewDelegateID()
	childID := identifier.MustNewSessionID()
	restrictedParent := t.TempDir()
	workingDir := filepath.Join(restrictedParent, "lane")
	if err := os.MkdirAll(workingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	storePath := delegateResourceStorePath(stateDir, meta.ID)
	store, err := delegatestore.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.Load()
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_100, 0).UTC()
	_, _, err = store.AppendBatch(state, []delegatestore.Event{{
		Kind:       delegatestore.EventDelegateCreated,
		TS:         now,
		DelegateID: delegateID,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:    childID,
			TranscriptRef:     bucketref.RefFor("", childID),
			OwnerSessionID:    meta.ID,
			VisibleSessionID:  meta.ID,
			Task:              "remain resumable across operational I/O failure",
			AgentType:         "default",
			ResolvedProfileID: "openai",
			ResolvedModel:     "gpt-5.2",
			ToolNameCeiling:   []string{"communicate"},
			WorkingDir:        workingDir,
			Resumable:         true,
		}},
	}})
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	childMeta := meta
	childMeta.ID = childID
	childMeta.ParentSessionID = meta.ID
	childMeta.IsSubagent = true
	if err := schema.SaveSessionMeta(stateDir, childMeta); err != nil {
		t.Fatal(err)
	}
	transcriptPath := schema.SessionTranscriptPath(stateDir, childID)
	writer, err := transcript.NewWriter(transcriptPath, transcript.Header{
		SessionID:       childID,
		ParentSessionID: meta.ID,
		Task:            "remain resumable across operational I/O failure",
		CreatedAt:       now,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		WorkingDir:      workingDir,
		Depth:           1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	storeBytes, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	return idleDelegateRestoreInputFixture{
		meta:           meta,
		client:         client,
		profile:        profile,
		stateDir:       stateDir,
		rootWorkingDir: rootWorkingDir,
		delegateID:     delegateID,
		storePath:      storePath,
		storeBytes:     storeBytes,
		workingDir:     workingDir,
		metaPath:       schema.SessionMetaPath(stateDir, childID),
		transcriptPath: transcriptPath,
	}
}

func assertOperationalRestoreInputErrorPreservesDelegate(t *testing.T, fixture idleDelegateRestoreInputFixture, testOnly testConfig, wantErr error) {
	t.Helper()
	restored, restoreErr := restoreDelegateResourceBootstrapSessionWithTestConfig(
		fixture.client,
		fixture.profile,
		fixture.rootWorkingDir,
		fixture.meta,
		fixture.stateDir,
		testOnly,
	)
	if restored != nil {
		restored.Close()
	}
	if !errors.Is(restoreErr, wantErr) {
		t.Errorf("restore error = %v, want operational I/O error %v", restoreErr, wantErr)
	}
	gotBytes, err := os.ReadFile(fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, fixture.storeBytes) {
		t.Error("delegate store bytes changed after operational restore-input failure")
	}
	events, err := delegatestore.ReadEvents(fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	aggregate := state[fixture.delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || aggregate.NotResumableReason != "" {
		t.Errorf("delegate after operational restore-input failure = %#v, want unchanged idle resumability", aggregate)
	}
}

func newDelegateResourceBootstrapSession(t *testing.T) (*Session, *llm.Client, *provider.Profile) {
	t.Helper()
	stateDir := t.TempDir()
	workspace := t.TempDir()
	adapter := &fakeAdapter{name: "openai"}
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, client, profile
}

func closedDelegateResourceBootstrapFixture(t *testing.T) (schema.SessionMeta, *llm.Client, *provider.Profile, string, string, *fakeAdapter) {
	t.Helper()
	return closedDelegateResourceBootstrapFixtureInState(t, realTempDirForTest(t))
}

// closedDelegateResourceBootstrapFixtureInState bootstraps the closed parent
// session inside a caller-chosen state directory — the shared-state-root
// shape, where the session that later examines this parent resolves its
// evidence through that same root.
func closedDelegateResourceBootstrapFixtureInState(t *testing.T, stateDir string) (schema.SessionMeta, *llm.Client, *provider.Profile, string, string, *fakeAdapter) {
	t.Helper()
	workspace := t.TempDir()
	adapter := &fakeAdapter{name: "openai"}
	client := llm.NewClient()
	client.Register(adapter)
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := sess.Meta()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		sess.Close()
		t.Fatal(err)
	}
	sess.Close()
	return meta, client, profile, stateDir, workspace, adapter
}

func restoreDelegateResourceBootstrapSession(client *llm.Client, profile *provider.Profile, workspace string, meta schema.SessionMeta, stateDir string) (*Session, error) {
	return restoreDelegateResourceBootstrapSessionWithTestConfig(client, profile, workspace, meta, stateDir, testConfig{sandboxProber: bwrapCapableProber(workspace)})
}

func restoreDelegateResourceBootstrapSessionWithTestConfig(client *llm.Client, profile *provider.Profile, workspace string, meta schema.SessionMeta, stateDir string, testOnly testConfig) (*Session, error) {
	testOnly.skipGitSnapshot = true
	testOnly.minimalSystemPrompt = true
	return RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{
		StateDir:    stateDir,
		ForceRealIO: true,
		testOnly:    testOnly,
	})
}

func appendLegacyBootstrapEvents(t *testing.T, path string, events ...jobstore.Event) {
	t.Helper()
	store, err := jobstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close() //nolint:errcheck
	for _, event := range events {
		if err := store.Append(event); err != nil {
			t.Fatal(err)
		}
	}
}

func delegateControllerPointer(t *testing.T, sess *Session) uintptr {
	t.Helper()
	field := reflect.ValueOf(sess).Elem().FieldByName("delegateController")
	if !field.IsValid() {
		t.Fatal("Session has no root-owned delegate controller")
	}
	if field.Kind() != reflect.Pointer {
		t.Fatalf("Session.delegateController kind = %s, want pointer", field.Kind())
	}
	return field.Pointer()
}

func delegateOwnerID(t *testing.T, sess *Session) string {
	t.Helper()
	field := reflect.ValueOf(sess).Elem().FieldByName("owningDelegateID")
	if !field.IsValid() {
		t.Fatal("Session has no stable delegate owner ID")
	}
	if field.Kind() != reflect.String {
		t.Fatalf("Session.owningDelegateID kind = %s, want string", field.Kind())
	}
	return field.String()
}

func removeDelegateStoreIfPresent(t *testing.T, stateDir, rootSessionID string) {
	t.Helper()
	if err := os.Remove(delegateResourceStorePath(stateDir, rootSessionID)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func delegateResourceStorePath(stateDir, rootSessionID string) string {
	return filepath.Join(stateDir, schema.SessionsSubdir, rootSessionID, "delegates.jsonl")
}

func TestDelegateRestoreOperationalIOError(t *testing.T) {
	t.Parallel()
	// Nil and ErrNotExist are not operational errors.
	if delegateRestoreOperationalIOError(nil) {
		t.Error("nil should not be operational")
	}
	if delegateRestoreOperationalIOError(os.ErrNotExist) {
		t.Error("ErrNotExist should not be operational")
	}
	// PathError is operational.
	if !delegateRestoreOperationalIOError(&os.PathError{Op: "open", Path: "/x", Err: syscall.EACCES}) {
		t.Error("PathError should be operational")
	}
	// SyscallError is operational.
	if !delegateRestoreOperationalIOError(&os.SyscallError{Syscall: "open", Err: syscall.EIO}) {
		t.Error("SyscallError should be operational")
	}
	// Raw errno is operational.
	if !delegateRestoreOperationalIOError(syscall.EIO) {
		t.Error("Errno should be operational")
	}
	// Generic error is not operational.
	if delegateRestoreOperationalIOError(errors.New("generic")) {
		t.Error("generic error should not be operational")
	}
}

func TestMissingDelegateRestoreInputReason(t *testing.T) {
	t.Parallel()
	stat := os.Stat
	readFile := os.ReadFile

	// Missing resume metadata (empty child session ID).
	reason, err := missingDelegateRestoreInputReason("/tmp", delegatestore.Descriptor{}, stat, readFile)
	if err != nil || reason != notResumableMissingDelegateResumeMetadata {
		t.Fatalf("empty descriptor: reason=%q err=%v", reason, err)
	}

	// Malformed transcript ref (childID mismatch).
	desc := delegatestore.Descriptor{
		ChildSessionID:    "child",
		Task:              "task",
		AgentType:         "general",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		TranscriptRef:     "local:other",
	}
	reason, err = missingDelegateRestoreInputReason("/tmp", desc, stat, readFile)
	if err != nil || reason != notResumableParentLinkageUnavailable {
		t.Fatalf("mismatched ref: reason=%q err=%v", reason, err)
	}

	// Empty stateDir -> missing child session meta.
	desc.TranscriptRef = "local:child"
	reason, err = missingDelegateRestoreInputReason("", desc, stat, readFile)
	if err != nil || reason != notResumableMissingChildSessionMeta {
		t.Fatalf("empty stateDir: reason=%q err=%v", reason, err)
	}

	// WorkingDir missing -> working_dir_missing.
	tmpDir := t.TempDir()
	missingDir := filepath.Join(tmpDir, "nonexistent")
	desc.WorkingDir = missingDir
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableWorkingDirMissing {
		t.Fatalf("missing working dir: reason=%q err=%v", reason, err)
	}

	// WorkingDir stat error (non-ErrNotExist) -> operational error.
	desc.WorkingDir = missingDir
	errStat := func(string) (os.FileInfo, error) { return nil, syscall.EIO }
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, errStat, readFile)
	if err == nil {
		t.Fatalf("stat error should propagate: reason=%q", reason)
	}

	// Missing child session meta file.
	desc.WorkingDir = ""
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableMissingChildSessionMeta {
		t.Fatalf("missing meta file: reason=%q err=%v", reason, err)
	}

	// Corrupt child session meta (invalid JSON).
	childID := "02" + strings.Repeat("a", 20)
	metaPath := schema.SessionMetaPath(tmpDir, childID)
	if err := os.MkdirAll(filepath.Dir(metaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	desc.ChildSessionID = childID
	desc.TranscriptRef = bucketref.RefFor("", childID)
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableCorruptChildSessionMeta {
		t.Fatalf("corrupt meta: reason=%q err=%v", reason, err)
	}

	// Meta with wrong ID.
	validMeta, _ := json.Marshal(schema.SessionMeta{ID: "wrong"})
	if err := os.WriteFile(metaPath, validMeta, 0o644); err != nil {
		t.Fatal(err)
	}
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableCorruptChildSessionMeta {
		t.Fatalf("wrong ID meta: reason=%q err=%v", reason, err)
	}

	// Valid meta but missing transcript -> missing child transcript.
	correctMeta, _ := json.Marshal(schema.SessionMeta{ID: childID})
	if err := os.WriteFile(metaPath, correctMeta, 0o644); err != nil {
		t.Fatal(err)
	}
	reason, err = missingDelegateRestoreInputReason(tmpDir, desc, stat, readFile)
	if err != nil || reason != notResumableMissingChildTranscript {
		t.Fatalf("missing transcript: reason=%q err=%v", reason, err)
	}
}

func TestCovDelegateRestoreStat(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Non-existent file — error.
	_, err := s.delegateRestoreStat(t.TempDir() + "/nonexistent")
	if err == nil {
		t.Fatal("non-existent file should return error")
	}
}

func TestCovDelegateRestoreReadFile(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Non-existent file — error.
	_, err := s.delegateRestoreReadFile(t.TempDir() + "/nonexistent")
	if err == nil {
		t.Fatal("non-existent file should return error")
	}
}

// TestRuntimeForDelegateOwner_NilController covers the nil-controller guard
// in runtimeForDelegateOwnerLocked.
func TestRuntimeForDelegateOwner_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if got := c.runtimeForDelegateOwnerLocked(delegateSnapshot{}); got != nil {
		t.Fatal("expected nil for nil controller")
	}
}

// Legacy-retirement allowlist:
//   - delegate_resource_bootstrap_test.go and
//     internal/supervision/job/legacy_delegate_test.go may construct legacy
//     delegate rows to check recognition, warnings and journal retention;
//   - agent/internal/transcriptview/job.go, transcript_views_test.go, and
//     delegate_resource_tools_test.go may decode historical activation IDs
//     only to keep old transcripts readable;
//   - doctor stable-readonly fixtures may retain the same literal rows only to
//     prove explicit legacy diagnostics;
//   - the Task 8 watch journal and stable controller retain typed source and
//     receiver delegate identities. Receivers are derived from the watching
//     session at registration; these fields are not a public receiver input,
//     delegate JobRecord, or alternate delivery authority.
//
// None of those fixtures is a live control alias, reducer branch, migration,
// compatibility path, or writable authority.

func TestDelegateLegacyDormancy_NoDelegateJobRecordCanBeCreated(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			return errors.New("stop after stable commit")
		}
		return nil
	}

	call := root.reg.ExecuteCall(context.Background(), root.currentEnv(), llm.ToolCallData{
		ID:        "legacy-dormancy-create",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"prove stable-only creation"}`),
	})
	if call.IsError {
		t.Fatalf("registered delegate returned transport error: %s", call.Output)
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(toolResultJSON(call), &result); err != nil {
		t.Fatalf("decode registered delegate result: %v", err)
	}
	var delegateID string
	if err := json.Unmarshal(result["delegate_id"], &delegateID); err != nil || !strings.HasPrefix(delegateID, "dlg_") {
		t.Fatalf("registered stable identity = %q, err %v", delegateID, err)
	}
	for _, field := range []string{"job_id", "started_job_id", "latest_job_id", "activation_job_id"} {
		if _, exists := result[field]; exists {
			t.Fatalf("registered delegate result exposed %s: %s", field, toolResultJSON(call))
		}
	}
	records, err := loadStoredJobs(root.jobManager)
	if err != nil {
		t.Fatalf("load shell job store: %v", err)
	}
	for _, record := range records {
		if record != nil && string(record.Type) == "delegate" {
			t.Fatalf("registered stable create produced delegate JobRecord %q: %+v", record.JobID, record)
		}
	}
}

func TestDelegateLegacyDormancy_NoActivationAliasResolvesForLiveControl(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	const delegateID = "dlg_live_without_activation"
	seedStableToolRunningDelegate(t, root, delegateID, "", time.Unix(10, 0).UTC())
	var cancelled atomic.Int32
	root.delegateController.mu.Lock()
	root.delegateController.live[delegateID].binding.cancel = func() { cancelled.Add(1) }
	root.delegateController.mu.Unlock()

	for _, toolCall := range []llm.ToolCallData{
		{ID: "legacy-status", Name: "job_status", Arguments: json.RawMessage(`{"job_id":"job_legacy_activation"}`)},
		{ID: "legacy-stop", Name: "job_stop", Arguments: json.RawMessage(`{"job_id":"job_legacy_activation"}`)},
	} {
		result := root.reg.ExecuteCall(context.Background(), root.currentEnv(), toolCall)
		if !result.IsError {
			t.Fatalf("registered %s resolved retired activation alias: %s", toolCall.Name, result.Output)
		}
	}
	if cancelled.Load() != 0 {
		t.Fatalf("retired activation alias cancelled live stable delegate %d times", cancelled.Load())
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, delegateID)
	if !aggregate.CurrentRunOpen {
		t.Fatalf("retired activation alias changed stable aggregate: %+v", aggregate)
	}
}

func TestDelegateLegacyDormancy_StableWatchJournalStillDelivers(t *testing.T) {
	TestDelegateWatch_ReceiverFsyncPrecedesDeliveredAck(t)
}

func TestDelegateLegacyDormancy_QuietSupervisionStillDelivers(t *testing.T) {
	TestDelegateResourceSupervision_QuietWatchdogUsesTenMinuteThresholdAndThirtySecondChecks(t)
}

func TestDelegateLegacyDormancy_RetentionStillReclaimsOnAdmission(t *testing.T) {
	TestDelegateRuntimeReclaim_CreateAndColdRestoreTriggerReclamation(t)
}

func TestDelegateLegacyDormancy_ShellParentDelegateIDStillRoutes(t *testing.T) {
	TestDelegateShell_ParentDelegateIDReplacesSyntheticParentJob(t)
	TestDelegateShell_OutputStatusWatchAndStopRemainJobAddressed(t)
}

func TestDelegateLegacyDormancy_HistoricalSendStillRendersReadOnly(t *testing.T) {
	TestDelegateReadOnly_HistoricalSendRendersWithoutLiveAlias(t)
}

func TestDelegateLegacyDormancy_LegacyLifecycleAndWatchRowsAreIgnored(t *testing.T) {
	TestDelegateResourceBootstrap_LegacyDelegateStateIsIgnoredAndStartupProceeds(t)
}

func TestDelegateWorktree_LiveGuardUsesDelegateState(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, id)

	handles := r.s.liveWorkUnder(lanePath)
	wantHandle := aggregate.Descriptor.ChildSessionID + subagentRetainedIdleLabel
	if !reflect.DeepEqual(handles, []string{wantHandle}) {
		t.Fatalf("stable live-work handles = %v, want [%q] without a delegate JobRecord; aggregate=%#v", handles, wantHandle, aggregate)
	}
	plan, ok := r.s.retainedIdleDisposal(lanePath, handles)
	if !ok || !reflect.DeepEqual(plan.StableDelegateIDs, []string{id}) || len(plan.SharedChildIDs) != 0 {
		t.Fatalf("stable retained-idle resolution = (%+v, %t), want ([%s], true)", plan, ok, id)
	}
}

func TestDelegateWorktree_RootCloseCleansEligibleScratch(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)

	r.s.Close()

	if worktree.CheckoutPresent(lanePath) {
		t.Fatalf("root close retained eligible stable isolation lane %s", lanePath)
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, id)
	if aggregate.Resumable || aggregate.Phase != delegatestore.PhaseClosed || aggregate.NotResumableReason != stableWorktreeDisposalReason {
		t.Fatalf("root-close aggregate = %#v, want closed with %q", aggregate, stableWorktreeDisposalReason)
	}
}

// TestDelegateWorktree_DisposeGateCatchesReceiverRoutedWatch covers
// issue #695: a stable-receiver watch (the observer-sidecar class, #655)
// synthesizes send.To as the stableWatchReceiverTarget sentinel, never the
// delegate ID, so the dispose gate's plain send.To/ResolvedSendTo comparison
// against id misses it. The gate must also catch a watch whose receiver
// identity (receiverSessionID/receiverDelegateID) names the delegate being
// disposed.
func TestDelegateWorktree_DisposeGateCatchesReceiverRoutedWatch(t *testing.T) {
	r := newWorktreeRepo(t)
	id, _, _ := r.seedStableIsolationLane(t)

	childSessionID := "child-" + id
	key := watchKey{
		VisibleSessionID:   r.s.id,
		Target:             "job_source",
		SendTo:             watch.StableReceiverTarget,
		ReceiverSessionID:  childSessionID,
		ReceiverDelegateID: id,
	}
	cfg := &watchConfig{
		watchID:            "w1",
		target:             "job_source",
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  childSessionID,
		receiverDelegateID: id,
		stableReceiver:     true,
	}
	r.s.jobManager.mu.Lock()
	r.s.jobManager.watches.Put(key, cfg)
	r.s.jobManager.mu.Unlock()

	_, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err == nil {
		t.Fatal("expected dispose to be refused while a receiver-routed watch targets the delegate, got success")
	}
	// The watch is still registered: a refusal must not clear another
	// component's watch registration as a side effect.
	snapshot, _ := r.s.jobManager.observeWatchByID(cfg.watchID)
	stillArmed := snapshot != nil
	if !stillArmed {
		t.Fatal("watch-gate refusal dropped the watch registration it refused on")
	}
	// The watch is the only blocker: with it cleared, the same dispose
	// succeeds. That is what makes this the watch gate's refusal and not some
	// other refusal that also leaves the lane in place.
	r.s.jobManager.mu.Lock()
	r.s.jobManager.watches.Remove(key)
	r.s.jobManager.mu.Unlock()
	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("dispose after clearing the watch = %v, want success", err)
	}
}

func TestDelegateWorktree_ExplicitDisposalPreservesDirtyAndD0Checks(t *testing.T) {
	t.Run("dirty", func(t *testing.T) {
		r := newWorktreeRepo(t)
		id, lanePath, _ := r.seedStableIsolationLane(t)
		if err := os.WriteFile(filepath.Join(lanePath, "dirty"), []byte("preserve"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err == nil {
			t.Fatal("dirty stable disposal succeeded, want dirty refusal")
		}
		assertStableWorktreeResumable(t, r.s.delegateController, id, true)
		if !worktree.CheckoutPresent(lanePath) {
			t.Fatal("dirty refusal destroyed stable lane")
		}
		// The uncommitted file is still there and still uncommitted: the
		// refusal preserved the work rather than discarding it.
		if _, statErr := os.Stat(filepath.Join(lanePath, "dirty")); statErr != nil {
			t.Fatalf("dirty refusal removed the uncommitted file: %v", statErr)
		}
		if status := wtGit(t, lanePath, "status", "--porcelain"); !strings.Contains(status, "dirty") {
			t.Fatalf("dirty refusal changed the lane's git status: %q", status)
		}
	})

	t.Run("unmerged", func(t *testing.T) {
		r := newWorktreeRepo(t)
		id, lanePath, _ := r.seedStableIsolationLane(t)
		commitStableLaneChange(t, lanePath)

		tipBefore := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
		if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err == nil {
			t.Fatal("unmerged stable disposal succeeded, want D0 refusal")
		}
		assertStableWorktreeResumable(t, r.s.delegateController, id, true)
		if !worktree.CheckoutPresent(lanePath) {
			t.Fatal("D0 refusal destroyed stable lane")
		}
		// The D0 refusal is about the unmerged tip: the commit must survive at
		// the same SHA, not be discarded or rewritten.
		if tipAfter := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD")); tipAfter != tipBefore {
			t.Fatalf("D0 refusal moved the lane tip: got %s, want %s", tipAfter, tipBefore)
		}
	})
}

func TestDelegateWorktree_ForcePreservesLockProvenanceAndEvidence(t *testing.T) {
	t.Run("foreign lock still refuses", func(t *testing.T) {
		r := newWorktreeRepo(t)
		id, lanePath, _ := r.seedStableIsolationLane(t)
		wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
		wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "foreign-owner", lanePath)

		if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{Force: true, ForceDirty: true}); err == nil {
			t.Fatal("forced foreign-lock disposal succeeded, want provenance refusal")
		}
		assertStableWorktreeResumable(t, r.s.delegateController, id, true)
		if !worktree.CheckoutPresent(lanePath) {
			t.Fatal("force bypassed foreign lock provenance")
		}
		// Force must not release a lock it does not own: this lane is still
		// locked, with exactly the reason the other owner set. Resolve the
		// entry for lanePath itself, so a lock held by some other worktree
		// cannot stand in for this one.
		porcelain := worktree.ParsePorcelain(wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"))
		entry, _ := worktree.EntryAt(porcelain, lanePath)
		if !entry.Locked || entry.LockReason != "foreign-owner" {
			t.Fatalf("lane lock after forced refusal = (locked=%t, reason=%q), want (true, %q)", entry.Locked, entry.LockReason, "foreign-owner")
		}
	})

	t.Run("owned changed lane closes with evidence", func(t *testing.T) {
		r := newWorktreeRepo(t)
		id, lanePath, _ := r.seedStableIsolationLane(t)
		commitStableLaneChange(t, lanePath)

		result, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{Force: true})
		if err != nil {
			t.Fatalf("forced stable disposal: %v", err)
		}
		if result.DelegateID != id || result.LanePath != lanePath || result.Branch != id {
			t.Fatalf("forced stable disposal evidence = %#v", result)
		}
		if worktree.CheckoutPresent(lanePath) {
			t.Fatal("forced owned stable lane was not removed")
		}
		assertStableWorktreeResumable(t, r.s.delegateController, id, false)
	})
}

func TestDelegateWorktree_ResumabilityClosureFsyncPrecedesDestruction(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	closureVisible := false
	r.s.worktree.Seams.DisposeBeforeRemove = func(string) {
		events, err := r.s.delegateController.store.Load()
		if err != nil {
			t.Fatalf("load stable store at destruction boundary: %v", err)
		}
		for _, event := range events {
			if event.DelegateID == id && event.ResumabilityClosed != nil && event.ResumabilityClosed.Reason == stableWorktreeDisposalReason {
				closureVisible = true
			}
		}
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("stable disposal: %v", err)
	}
	if !closureVisible {
		t.Fatal("worktree destruction began before the resumability closure was durably readable")
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Fatal("stable disposal left collectible lane")
	}
}

func TestDelegateWorktree_ClosureAppendFailureDestroysNothing(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	before := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	if err := r.s.delegateController.store.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("closure append failure = %v, want durable-store error", err)
	}
	if after := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"); after != before {
		t.Fatalf("append failure changed worktree registry:\n before %q\n after  %q", before, after)
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)
	if !worktree.CheckoutPresent(lanePath) || !r.branchExists(t, id) {
		t.Fatal("append failure destroyed the lane or branch")
	}
}

func TestDelegateWorktree_ClosureRejectsDurableRunningDescendantWithoutRuntimeClaims(t *testing.T) {
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	childID := "dlg_running_descendant"
	seedDelegateControllerRunning(t, r.s.delegateController, childID, parentID)
	r.s.delegateController.mu.Lock()
	delete(r.s.delegateController.live, childID)
	r.s.delegateController.mu.Unlock()

	before, err := r.s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = r.s.delegateController.closeStableWorktreeResumability(r.s, parentID, stableWorktreeDisposalReason, false)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("parent closure with durable running descendant = %v, want target busy", err)
	}
	after, loadErr := r.s.delegateController.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if len(after) != len(before) {
		t.Fatalf("parent closure appended %d event(s) while descendant ran", len(after)-len(before))
	}
	assertStableWorktreeResumable(t, r.s.delegateController, parentID, true)
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatal("parent lane was destroyed while its durable descendant ran")
	}
}

func TestDelegateWorktree_DisposeAlreadyClosedLanePreservesReason(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	const originalReason = "turn_budget_exhausted"
	closeStableWorktreeForTest(t, r.s, id, originalReason)

	result, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("dispose already-closed stable lane: %v", err)
	}
	if result.AlreadyDisposed {
		t.Fatalf("first physical disposal reported already disposed: %#v", result)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Fatal("clean permanently closed lane was not removed")
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, id)
	if aggregate.Resumable || aggregate.NotResumableReason != originalReason {
		t.Fatalf("physical disposal changed permanent closure = %#v, want %q", aggregate, originalReason)
	}
	eventsLog, err := r.s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	closures := 0
	for _, event := range eventsLog {
		if event.DelegateID == id && event.ResumabilityClosed != nil {
			closures++
			if event.ResumabilityClosed.Reason != originalReason {
				t.Fatalf("replacement closure reason = %q, want %q", event.ResumabilityClosed.Reason, originalReason)
			}
		}
	}
	if closures != 1 {
		t.Fatalf("resumability closure events = %d, want original event only", closures)
	}
}

func TestDelegateWorktree_AlreadyClosedHalfRemovedCleanupRejectsDurableRunningDescendant(t *testing.T) {
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	closeStableWorktreeForTest(t, r.s, parentID, stableWorktreeDisposalReason)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "remove", lanePath)
	if worktree.CheckoutPresent(lanePath) {
		t.Fatal("half-removed fixture retained its worktree")
	}
	childID := "dlg_half_removed_running_descendant"
	seedDelegateControllerRunning(t, r.s.delegateController, childID, parentID)
	r.s.delegateController.mu.Lock()
	delete(r.s.delegateController.live, childID)
	r.s.delegateController.mu.Unlock()

	result, err := r.s.worktreeDispose(context.Background(), parentID, worktree.DisposeOptions{})
	if err == nil {
		t.Errorf("already-closed half-removed cleanup with durable running descendant = %#v, want refusal", result)
	}
	if !r.branchExists(t, parentID) {
		t.Error("already-closed half-removed cleanup deleted the branch while a durable descendant ran")
	}
	if _, sidecarErr := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), parentID); sidecarErr != nil {
		t.Errorf("already-closed half-removed cleanup deleted the sidecar while a durable descendant ran: %v", sidecarErr)
	}
}

func TestDelegateWorktree_AlreadyClosedLaneRevalidatesLateDurableRunningDescendant(t *testing.T) {
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	closeStableWorktreeForTest(t, r.s, parentID, stableWorktreeDisposalReason)
	childID := "dlg_late_running_descendant"
	injected := false
	scriptedGitRunner(r.s, func(args []string) (string, error, bool) {
		if !injected && scriptedArgs(args, statusArgv(lanePath)...) {
			injected = true
			seedDelegateControllerRunning(t, r.s.delegateController, childID, parentID)
			r.s.delegateController.mu.Lock()
			delete(r.s.delegateController.live, childID)
			r.s.delegateController.mu.Unlock()
		}
		return "", nil, false
	})

	result, err := r.s.worktreeDispose(context.Background(), parentID, worktree.DisposeOptions{})
	if !injected {
		t.Fatal("late descendant fixture did not reach the post-snapshot validation boundary")
	}
	if err == nil {
		t.Errorf("already-closed cleanup after late durable admission = %#v, want refusal", result)
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Error("already-closed cleanup destroyed the lane after late durable admission")
	}
	if !r.branchExists(t, parentID) {
		t.Error("already-closed cleanup deleted the branch after late durable admission")
	}
}

func TestDelegateWorktree_CleanupFailureReportsRetainedResidueWithoutReopen(t *testing.T) {
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	r.s.worktree.Seams.DisposeBeforeRemove = func(path string) {
		if err := os.WriteFile(filepath.Join(path, "late-dirty"), []byte("retain"), 0o600); err != nil {
			t.Fatalf("inject late dirty write: %v", err)
		}
	}

	result, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("late cleanup failure: %v", err)
	}
	if !strings.Contains(result.Message, "retained residue") {
		t.Fatalf("cleanup failure result = %#v, want retained-residue evidence", result)
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatal("late dirty residue was destroyed")
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, id)
	if aggregate.Resumable || aggregate.NotResumableReason != stableWorktreeDisposalReason {
		t.Fatalf("physical cleanup failure reopened stable aggregate: %#v", aggregate)
	}
	if err := worktree.DeleteSidecar(r.metaDir(t, r.canonicalMain(t)), id); err != nil {
		t.Fatalf("remove retained sidecar: %v", err)
	}
	retry, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("retry after sidecar loss: %v", err)
	}
	if !retry.AlreadyDisposed || !strings.Contains(retry.Message, "retained residue") {
		t.Fatalf("retry after sidecar loss = %#v, want honest retained-residue evidence", retry)
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatal("retry after sidecar loss destroyed retained residue")
	}
}

func TestDelegateWorktree_DisposalAndRestartAreIdempotent(t *testing.T) {
	r := newWorktreeRepo(t)
	id, _, _ := r.seedStableIsolationLane(t)

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("first disposal: %v", err)
	}
	second, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil || !second.AlreadyDisposed {
		t.Fatalf("same-process repeat = (%#v, %v), want already disposed", second, err)
	}

	events, err := r.s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	restarted := reopenStableWorktreeController(t, r.s, events)
	r.s.delegateController = restarted
	third, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil || !third.AlreadyDisposed {
		t.Fatalf("restart repeat = (%#v, %v), want already disposed", third, err)
	}
}

func TestDelegateWorktree_SandboxRestoreUsesDescriptorNotLegacyJob(t *testing.T) {
	descriptorDir := t.TempDir()
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.WorkingDir = descriptorDir
		descriptor.LocalEnvPolicy = "default"
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("stable descriptor restore without delegate JobRecord: %v", err)
	}
	if !restored {
		t.Fatal("stable descriptor restore unexpectedly reused a resident child")
	}
	defer func() {
		sub.sess.discardRestoredCandidate()
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	}()
	if got := sub.sess.currentEnv().WorkingDirectory(); got != descriptorDir {
		t.Fatalf("restored working directory = %q, want stable descriptor %q", got, descriptorDir)
	}
}

func (r *wtRepo) seedStableIsolationLane(t *testing.T) (delegateID, lanePath, baseSHA string) {
	return r.seedStableIsolationLaneOpts(t, "")
}

// seedStableIsolationLaneOpts seeds a finished stable delegate whose isolation
// lane is cut on branch ("" means the delegate id), so disposal-surface tests
// can drive a lane whose git branch differs from its directory name — the
// divergent-branch lifecycle canary shape.
func (r *wtRepo) seedStableIsolationLaneOpts(t *testing.T, branch string) (delegateID, lanePath, baseSHA string) {
	t.Helper()
	delegateID = r.s.delegateController.newDelegateID()
	lanePath, _, baseSHA, _, _, err := r.s.createDelegateWorktree(context.Background(), delegateID, branch)
	if err != nil {
		t.Fatalf("create stable delegate worktree: %v", err)
	}
	descriptor := delegatestore.Descriptor{
		ChildSessionID:   "child-" + delegateID,
		TranscriptRef:    bucketref.RefFor("", "child-"+delegateID),
		OwnerSessionID:   r.s.id,
		VisibleSessionID: r.s.id,
		Task:             "stable worktree fixture",
		AgentType:        "default",
		ToolNameCeiling:  []string{"communicate"},
		WorkingDir:       lanePath,
		LocalEnvPolicy:   "default",
		Isolation:        "worktree",
		Resumable:        true,
	}
	if branch != "" {
		descriptor.WorktreeBranch = branch
	}
	lease := delegateLease{delegateID: delegateID, generation: 1}
	r.s.delegateController.mu.Lock()
	_, err = r.s.delegateController.appendLocked(
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: delegateID,
			Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
		},
		delegateControllerRunStartedEvent(delegateID, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()),
	)
	if err == nil {
		r.s.delegateController.live[delegateID] = &delegateLiveState{binding: readyDelegateBinding(lease, nil)}
		r.s.delegateController.turnsInUse++
	}
	r.s.delegateController.mu.Unlock()
	if err != nil {
		t.Fatalf("seed stable delegate: %v", err)
	}
	plans, err := r.s.delegateController.FinishGeneration(lease, delegateFinish{
		outcome: delegatestore.OutcomeFailed,
		reason:  "fixture complete",
		endedAt: time.Unix(20, 0).UTC(),
	})
	if err != nil {
		t.Fatalf("finish stable delegate: %v", err)
	}
	for _, plan := range plans.deliveries {
		token, admitted, deliveryErr := r.s.delegateController.BeginDelivery(plan)
		if deliveryErr != nil || !admitted {
			t.Fatalf("begin fixture delivery: admitted=%t err=%v", admitted, deliveryErr)
		}
		if _, deliveryErr := r.s.delegateController.CompleteDelivery(token, true); deliveryErr != nil {
			t.Fatalf("acknowledge fixture delivery: %v", deliveryErr)
		}
	}
	return delegateID, lanePath, baseSHA
}

func closeStableWorktreeForTest(t *testing.T, owner *Session, id, reason string) {
	t.Helper()
	_, _, plans, err := owner.delegateController.closeStableWorktreeResumability(owner, id, reason, false)
	if err != nil {
		t.Fatalf("seed permanent resumability closure: %v", err)
	}
	owner.delegateController.emitDelegateUpdates(plans)
}

func assertStableWorktreeResumable(t *testing.T, controller *delegateTreeController, id string, want bool) {
	t.Helper()
	aggregate := delegateAggregateSnapshot(t, controller, id)
	if aggregate.Resumable != want {
		t.Fatalf("delegate %s resumable = %t, want %t (reason %q)", id, aggregate.Resumable, want, aggregate.NotResumableReason)
	}
	if !want && aggregate.NotResumableReason != stableWorktreeDisposalReason {
		t.Fatalf("delegate %s close reason = %q, want %q", id, aggregate.NotResumableReason, stableWorktreeDisposalReason)
	}
}

func commitStableLaneChange(t *testing.T, lanePath string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(lanePath, "change"), []byte("committed change"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtGit(t, lanePath, "add", "change")
	wtGit(t, lanePath, "-c", "user.email=test@example.com", "-c", "user.name=Test", "commit", "-m", "lane change")
}

func reopenStableWorktreeController(t *testing.T, root *Session, events []delegatestore.Event) *delegateTreeController {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range events {
		events[i].Seq = 0
	}
	if _, _, err := store.AppendBatch(state, events); err != nil {
		t.Fatal(err)
	}
	controller, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootRuntime:   root,
		rootSessionID: root.id,
		stateDir:      root.stateDir,
		worktreeRoot:  filepath.Join(root.stateDir, "worktrees"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return controller
}

func TestDelegateWorktree_HardenedGitFlagsSuppressHooks(t *testing.T) {
	t.Parallel()
	cfg := worktreeTestSessionConfig()
	cfg.testOnly.minimalWorktreeToolRegistry = false
	r := newWorktreeRepoWithConfig(t, cfg, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sentinel := seedPoisonousHookRepo(t, r.mainRoot)

	result := r.s.createDelegate(context.Background(), delegateArgs{
		Task:      "inspect lane",
		Isolation: "worktree",
	})
	if result.Err != nil {
		t.Fatalf("createDelegate isolation=worktree with poisonous hook: %v", result.Err)
	}
	if sub := r.s.getSub(result.ChildSessionID); sub != nil {
		<-sub.done
	}
	if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("post-checkout hook executed during delegate worktree creation: sentinel stat=%v", statErr)
	}
}

func TestDelegateResourceRuntime_RunningSendPersistsBeforeAck(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	fs := &delegateSteerBarrierFS{Fs: afero.NewMemMapFs()}
	attachDelegateSteerRuntime(t, c, "dlg_target", fs)
	fs.controller = c
	fs.syncEntered = make(chan struct{})
	fs.allowSync = make(chan struct{})
	fs.blockSync = true

	result := make(chan error, 1)
	go func() {
		_, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "persist me")
		result <- err
	}()
	<-fs.syncEntered
	select {
	case err := <-result:
		t.Fatalf("Steer returned before transcript fsync: %v", err)
	default:
	}
	close(fs.allowSync)
	if err := <-result; err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if !fs.controllerWasUnlocked {
		t.Fatal("controller mutex was held at the transcript durability boundary")
	}
}

func TestDelegateResourceRuntime_RestoresDescriptorPluginDirs(t *testing.T) {
	pluginDir := makePluginDir(t, "delegate-selected")
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.PluginDirs = []string{pluginDir}
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	got := subagentConfigFromFrozenDescriptor(aggregate.Descriptor.Config, SessionConfig{PluginDirs: []string{"/parent/plugin"}})
	if !slices.Equal(got.PluginDirs, []string{pluginDir}) {
		t.Fatalf("restored delegate PluginDirs = %v, want [%q]", got.PluginDirs, pluginDir)
	}
}

func TestRestoredDelegatePostStartPopulationEmitsTaskCorrection(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.TaskTemplates = []taskpkg.TaskTemplate{{
			Title:  "Restored committed workflow",
			Prompt: "Resume the committed workflow.",
		}}
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	var recorder sessionEventRecorder
	root.SetDescendantEventFunc(recorder.record)

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("restoreIdle unexpectedly reused a resident child")
	}
	defer func() {
		sub.sess.discardRestoredCandidate()
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	}()

	relevant := childCurrentWorkEvents(recorder.snapshot(), fixture.childID)
	if len(relevant) < 2 {
		t.Fatalf("restored child current-work events = %#v, want SessionStart then TaskUpdated", relevant)
	}
	if relevant[0].Kind != events.EventSessionStart || relevant[1].Kind != events.EventTaskUpdated {
		t.Fatalf("restored child current-work order = [%s, %s], want start then update", relevant[0].Kind, relevant[1].Kind)
	}
	start := relevant[0].Data.(events.SessionStartData)
	if start.CurrentWork == nil || start.CurrentWork.Tasks == nil || start.CurrentWork.Tasks.Total != 0 {
		t.Fatalf("restored child start = %+v, want empty pre-fallback tasks", start.CurrentWork)
	}
	update := relevant[1].Data.(events.TaskUpdatedData)
	if update.Current == nil || update.Current.Description != "Restored committed workflow" {
		t.Fatalf("restored task correction = %+v", update)
	}
	if update.TaskStoreOwnerSessionID != fixture.childID {
		t.Fatalf("restored task correction owner = %q, want child %q", update.TaskStoreOwnerSessionID, fixture.childID)
	}

	// A restored child whose tasks this restore seeded must be announced to the
	// same way a fresh spawn is: one plan message carrying every step and
	// naming the step to work first.
	sub.sess.mu.Lock()
	var queued []string
	for _, message := range sub.sess.inbox.SteeringSnapshot() {
		queued = append(queued, message.Text)
	}
	sub.sess.mu.Unlock()
	var plan string
	for _, text := range queued {
		if len(parseCurrentTaskElements(text)) > 0 {
			plan = text
		}
	}
	assertCurrentTaskElement(t, plan, 1, "Resume the committed workflow.")
}

func TestDelegateResourceRuntime_RunningSendDoesNotStartSuccessor(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
	owner := &Session{delegateController: c, delegateRootSessionID: "root-session"}
	outcome := (delegateRuntime{owner: owner}).send(context.Background(), "dlg_target", "steer", 0)
	if outcome.result.Err != nil || outcome.result.Action != "steered" {
		t.Fatalf("running send = %#v", outcome.result)
	}
	if generation := c.durable["dlg_target"].Generation; generation != 1 {
		t.Fatalf("running send generation = %d, want 1", generation)
	}
}

// A send without an owner or controller is refused before any delegate lookup.
func TestDelegateRuntimeSend_NilOwner(t *testing.T) {
	t.Parallel()
	var runtime delegateRuntime
	outcome := runtime.send(context.Background(), "dlg_1", "hello", 0)
	if outcome.result.Err == nil {
		t.Fatal("expected error for nil owner")
	}
}

func TestDelegateRuntimeSend_NilController(t *testing.T) {
	t.Parallel()
	runtime := delegateRuntime{owner: &Session{}}
	outcome := runtime.send(context.Background(), "dlg_1", "hello", 0)
	if outcome.result.Err == nil {
		t.Fatal("expected error for nil controller")
	}
}

// A send that names no delegate or carries no message is refused as a malformed
// request: it is not looked up as an unknown target and never wakes the delegate.
func TestDelegateRuntimeSend_RefusesMissingArguments(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("woken by an empty message") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	runtime := delegateRuntime{owner: root}
	if err := runtime.send(context.Background(), "", "hello", 0).result.Err; err == nil || errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("send without a delegate id = %v, want a malformed-request refusal", err)
	}
	if err := runtime.send(context.Background(), fixture.delegateID, "", 0).result.Err; err == nil {
		t.Fatal("send without a message was accepted")
	}
	if sub := root.subagents.get(fixture.childID); sub != nil {
		t.Fatal("a refused send brought the delegate's runtime up")
	}
}

func TestDelegateResourceRuntime_PositiveWaitCannotSteerAfterIdleToRunningTransition(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	delegateID := "dlg_target"
	seedDelegateControllerIdle(t, c, delegateID, "")
	root := &Session{delegateController: c, delegateRootSessionID: "root-session"}
	var liveRuntime *Session
	var interleavingLease delegateLease
	root.cfg.testOnly.delegateSendBeforePositiveWaitAdmission = func() {
		reservation, reserveErr := root.delegateController.ReserveStart(rootDelegateActor("root-session"), delegateID)
		if reserveErr != nil {
			t.Fatalf("interleaving ReserveStart: %v", reserveErr)
		}
		started, commitErr := root.delegateController.CommitStart(reservation)
		if commitErr != nil {
			t.Fatalf("interleaving CommitStart: %v", commitErr)
		}
		interleavingLease = started.lease
		liveRuntime = attachDelegateSteerRuntime(t, root.delegateController, delegateID, afero.NewMemMapFs())
		if started.lease.generation != 1 {
			t.Fatalf("interleaving generation = %d, want 1", started.lease.generation)
		}
	}

	outcome := (delegateRuntime{owner: root}).send(context.Background(), delegateID, "must not steer", 1000)
	if outcome.result.Err == nil || !errors.Is(outcome.result.Err, errDelegateTargetBusy) {
		t.Fatalf("positive-wait interleaving outcome = %#v, want busy refusal", outcome.result)
	}
	if outcome.result.Action == "steered" {
		t.Fatal("positive wait durably steered through the idle-to-running transition")
	}
	c = root.delegateController
	c.mu.Lock()
	aggregate := c.durable[delegateID]
	live := c.live[delegateID]
	pendingSteers := 0
	if live != nil {
		pendingSteers = len(live.pendingSteers)
	}
	steeringClaims := len(c.steeringClaims)
	c.mu.Unlock()
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseRunning || steeringClaims != 0 || pendingSteers != 0 {
		t.Fatalf("interleaving state = aggregate:%#v steeringClaims:%d pendingSteers:%d", aggregate, steeringClaims, pendingSteers)
	}
	if liveRuntime == nil {
		t.Fatal("interleaving did not install live runtime")
	}
	if _, err := c.FinishGeneration(interleavingLease, delegateFinish{}); err != nil {
		t.Fatalf("finish interleaving generation: %v", err)
	}
}

func TestDelegateResourceRuntime_IdleSendReservesOneSuccessor(t *testing.T) {
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "continue once", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("idle send = %#v", outcome.result)
	}
	<-entered
	c := root.delegateController
	c.mu.Lock()
	aggregate := c.durable[fixture.delegateID]
	generation := aggregate.Generation
	phase := aggregate.Phase
	reservations := len(c.reservations)
	c.mu.Unlock()
	if generation != 1 || phase != delegatestore.PhaseRunning || reservations != 0 {
		t.Fatalf("successor state = generation:%d phase:%s reservations:%d", generation, phase, reservations)
	}
	close(release)
}

func TestDelegateResourceRuntime_IdleRestoreFailureCommitsBeforeConstruction(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	wantErr := errors.New("injected cold delegate construction failure")
	committedBeforeConstruction := false
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point != "builtin_agents" {
			return nil
		}
		root.delegateController.mu.Lock()
		aggregate := root.delegateController.durable[fixture.delegateID]
		committedBeforeConstruction = aggregate != nil && aggregate.Generation == 1 && aggregate.CurrentRunOpen && aggregate.Phase == delegatestore.PhaseRunning
		root.delegateController.mu.Unlock()
		return wantErr
	}

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resume after commit", 0)
	if !committedBeforeConstruction {
		t.Fatal("cold delegate construction began before run_started committed")
	}
	if outcome.result.DelegateID != fixture.delegateID || !errors.Is(outcome.result.Err, wantErr) {
		t.Fatalf("post-commit restore failure = %#v, want stable identity and construction error", outcome.result)
	}
	if outcome.result.Status != jobstore.StatusFailed || outcome.result.Reason != "construction_failed" || outcome.result.Resumable == nil || !*outcome.result.Resumable || outcome.result.RunningInBackground || outcome.result.Action != "completed" {
		t.Fatalf("post-commit restore failure state = %#v, want completed failed/resumable", outcome.result)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, fixture.delegateID)
	if aggregate.Generation != 1 || aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen || !aggregate.Resumable || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "construction_failed" {
		t.Fatalf("durable restore failure = %#v, want generation-1 failed/resumable idle", aggregate)
	}
	if got := len(fixture.adapter.Requests()); got != 0 {
		t.Fatalf("provider requests after cold construction failure = %d", got)
	}
}

func TestDelegateResourceRuntime_RegisteredIdleRestoreFailureReturnsStableResult(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return errors.New("injected registered cold restore failure")
		}
		return nil
	}

	call := root.reg.ExecuteCall(context.Background(), root.env, llm.ToolCallData{
		ID:        "registered-cold-restore-failure",
		Name:      "delegate_send",
		Arguments: json.RawMessage(fmt.Sprintf(`{"to":%q,"content":"resume through registered tool"}`, fixture.delegateID)),
	})
	if !call.IsError {
		t.Fatalf("registered post-commit restore failure was not marked as an error: %s", call.Output)
	}
	var result struct {
		DelegateID          string `json:"delegate_id"`
		Status              string `json:"status"`
		Reason              string `json:"reason"`
		Resumable           *bool  `json:"resumable"`
		RunningInBackground bool   `json:"running_in_background"`
		Action              string `json:"action"`
		TranscriptRef       string `json:"transcript_ref"`
	}
	if err := json.Unmarshal(toolResultJSON(call), &result); err != nil {
		t.Fatalf("decode registered post-commit result: %v", err)
	}
	if result.DelegateID != fixture.delegateID || result.Status != string(jobstore.StatusFailed) || result.Reason != "construction_failed" || result.Resumable == nil || !*result.Resumable || result.RunningInBackground || result.Action != "completed" || result.TranscriptRef == "" {
		t.Fatalf("registered post-commit restore failure = %#v", result)
	}
}

func TestDelegateResourceRuntime_RegisteredIdleSendClampsInlineWaitOnSuccessAndFailure(t *testing.T) {
	for _, failure := range []bool{false, true} {
		path := "success"
		if failure {
			path = "postcommit failure"
		}
		for _, tc := range []struct {
			name      string
			requested int
			want      time.Duration
		}{
			{name: "minimum", requested: 1, want: time.Second},
			{name: "maximum", requested: 60_001, want: 60 * time.Second},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				// The child holds its first model turn until cleanup, so on the
				// success path no terminal packet can answer the inline wait:
				// the cancelled wait is the only thing that ends the send.
				root, fixture, entered, _ := newBlockingColdDelegateRuntime(t)
				if failure {
					root.cfg.testOnly.sessionInitFault = func(point string) error {
						if point == "builtin_agents" {
							return errors.New("injected clamp-path restore failure")
						}
						return nil
					}
				}

				callCtx, cancelCall := context.WithCancel(context.Background())
				defer cancelCall()
				callCtx = context.WithValue(callCtx, ctxToolCallID, "registered-wait-clamp")
				var observed bool
				var observedDuration time.Duration
				var observedDeadline bool
				root.cfg.testOnly.delegateInlineWaitReady = func(waitCtx context.Context, duration time.Duration) {
					observed = true
					observedDuration = duration
					_, observedDeadline = waitCtx.Deadline()
					if !failure {
						// Cancel only once the launched child is mid-turn.
						<-entered
					}
					cancelCall()
				}
				arguments, err := json.Marshal(map[string]any{
					"to":          fixture.delegateID,
					"content":     "exercise registered wait clamp",
					"max_wait_ms": tc.requested,
				})
				if err != nil {
					t.Fatal(err)
				}
				call := root.reg.ExecuteCall(callCtx, root.env, llm.ToolCallData{
					ID:        "registered-wait-clamp",
					Name:      "delegate_send",
					Arguments: arguments,
				})
				if call.IsError != failure {
					t.Fatalf("registered %s send IsError = %v, want %v: %s", path, call.IsError, failure, call.Output)
				}
				if !observed || !observedDeadline {
					t.Fatalf("registered %s wait was not observed with a deadline", path)
				}
				if observedDuration != tc.want {
					t.Fatalf("registered %s max_wait_ms=%d applied %s, want %s", path, tc.requested, observedDuration, tc.want)
				}
			})
		}
	}
}

func TestDelegateResourceRuntime_PostCommitFailureWaitsForPriorDelivery(t *testing.T) {
	fixture := newColdDelegateFixture(t, "missing-owner")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	c := root.delegateController
	firstReservation, err := c.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart first delivery: %v", err)
	}
	first, err := c.CommitStart(firstReservation)
	if err != nil {
		t.Fatalf("CommitStart first delivery: %v", err)
	}
	firstPlans := finishDelegateDeliveryGeneration(t, c, first.lease, "generation one")
	if len(firstPlans.deliveries) != 1 {
		t.Fatalf("first delivery plans = %#v", firstPlans.deliveries)
	}

	outcomes := make(chan delegateSendOutcome, 1)
	go func() {
		outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "generation two restore failure", 60_000)
	}()
	// The generation-two send has no dedicated completion signal -- it queues
	// behind the prior delivery under c.mu -- so this polls the aggregate
	// directly.
	testwait.Until(t, "post-commit failure queued behind prior delivery", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		aggregate := c.durable[fixture.delegateID]
		return aggregate != nil && aggregate.Generation == 2 && len(aggregate.PendingDeliveries) == 2
	})
	select {
	case outcome := <-outcomes:
		t.Fatalf("generation two returned before generation one receiver commit: %#v", outcome)
	default:
	}
	if err := root.executeDelegateMutationPlans(firstPlans); err != nil {
		t.Fatalf("commit generation one delivery: %v", err)
	}
	outcome := <-outcomes
	if outcome.result.DelegateID != fixture.delegateID || outcome.result.Status != jobstore.StatusFailed || outcome.commit == nil || outcome.commit.deliveryID != delegatetree.DeliveryID(fixture.delegateID, 2) {
		t.Fatalf("generation two failure handoff = %#v", outcome)
	}
	ackPlans, err := outcome.commit.Complete(true)
	if err != nil {
		t.Fatalf("acknowledge generation two: %v", err)
	}
	if err := root.executeDelegateMutationPlans(ackPlans); err != nil {
		t.Fatalf("execute generation two acknowledgement: %v", err)
	}
}

func TestDelegateResourceRuntime_InputCompensationFailureLatchesBeforeRunReset(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	var childID string
	root.cfg.testOnly.delegateInitialInputAppend = func(child *Session) {
		childID = child.id
		child.mu.Lock()
		writer := child.transcript
		child.mu.Unlock()
		if writer == nil {
			t.Fatal("restored child transcript is unavailable")
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("close child transcript: %v", err)
		}
		if err := root.delegateController.store.Close(); err != nil {
			t.Fatalf("close delegate store: %v", err)
		}
	}

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "fail input and compensation", 0)
	if outcome.result.DelegateID != fixture.delegateID || !errors.Is(outcome.result.Err, delegatestore.ErrStoreClosed) {
		t.Fatalf("double-failure send result = %#v, want stable identity and durable append error", outcome.result)
	}
	c := root.delegateController
	c.mu.Lock()
	aggregate := c.durable[fixture.delegateID]
	live := c.live[fixture.delegateID]
	turnsInUse := c.turnsInUse
	c.mu.Unlock()
	if aggregate == nil || aggregate.Generation != 1 || aggregate.Phase != delegatestore.PhaseRunning || !aggregate.CurrentRunOpen || live == nil || live.binding == nil || !live.recoveryRequired || turnsInUse != 1 {
		t.Fatalf("double-failure durable state = aggregate:%#v live:%#v capacity:%d", aggregate, live, turnsInUse)
	}
	sub := root.subagents.get(childID)
	if sub == nil {
		t.Fatal("failed restored runtime was not retained")
	}
	sub.mu.Lock()
	running := sub.running
	sub.mu.Unlock()
	if running {
		t.Fatal("subagent run state was reset before durable input admission")
	}
	if got := len(fixture.adapter.Requests()); got != 0 {
		t.Fatalf("provider requests after input compensation failure = %d", got)
	}

	reopened, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("reopen delegate store for cleanup: %v", err)
	}
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
}

func TestDelegateResourceRuntime_StopOwnsColdRestoreBeforeSideEffects(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	restoreReady := make(chan struct{})
	releaseRestore := make(chan struct{})
	root.delegateRestoreBeforeSideEffects = func(*Session) {
		close(restoreReady)
		<-releaseRestore
	}

	sendDone := make(chan delegateSendOutcome, 1)
	go func() {
		sendDone <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "race stop with cold restore", 0)
	}()
	<-restoreReady
	_, cancelPlan, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		close(releaseRestore)
		t.Fatalf("StopSubtree: %v", err)
	}
	if len(cancelPlan.children) != 1 || cancelPlan.children[0].id != fixture.childID {
		close(releaseRestore)
		t.Fatalf("stop-owned restored runtimes = %#v, want exact child %q", cancelPlan.children, fixture.childID)
	}
	executeDelegateCancelPlan(cancelPlan)
	close(releaseRestore)
	outcome := <-sendDone
	if outcome.result.DelegateID != fixture.delegateID {
		t.Fatalf("stopped cold restore outcome = %#v, want stable delegate identity", outcome.result)
	}
}

// parentCloseColdRestoreJoinWindow bounds how long a broken close may take to
// walk past an in-flight cold restore before this test declares it did not wait.
// With the tree-stop drain neutered, close arrives at the join in single-digit
// milliseconds (measured), so this leaves roughly two orders of magnitude of
// margin; it is dead time only on the green path.
const parentCloseColdRestoreJoinWindow = time.Second

// parentCloseFailedInlineResultWindow bounds how long a parent Close may take
// to return without waiting for a failed generation's optional inline result.
// This is a real assertion (Close must NOT wait), not a hang tripwire: the
// test fails if Close is still blocked at this window, proving it waited.
const parentCloseFailedInlineResultWindow = time.Second

// TestDelegateResourceRuntime_ParentCloseWaitsForColdRestoreSideEffects proves the
// ordering by a POSITIVE observation taken on the closing goroutine, not by
// watching Close fail to return.
//
// "Close has not returned yet" is unfalsifiable here, and measurably so (kata
// 0t1y): parent close blocks on the in-flight cold restore through a chain of
// redundant joins — the delegate-tree stop drain in closeRuntimeTree, and behind
// it subagentManager.waitForReconstructions — so deleting any single one leaves
// Close still parked for as long as the restore is held: measured at 10s with
// drainStopForClose neutered, and past a 2s window with waitForReconstructions
// deleted. A test that only checks Close has not returned therefore stays green
// against every one of them.
//
// So this test observes close from inside, at the in-flight-restore join it
// reaches only after the tree-stop drain has released it, and asserts a fact
// about the RESTORE at that instant: its side effects had already run. The
// ordering is established by the production code, not by the test's own
// sequencing — the test still holds releaseRestore while it watches for that
// arrival, so an early arrival is recorded with the restore demonstrably parked.
// The window below bounds only how long a broken close is given to arrive; the
// arrival itself is the evidence, and it is read after the fact.
func TestDelegateResourceRuntime_ParentCloseWaitsForColdRestoreSideEffects(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	restoreReady := make(chan struct{})
	releaseRestore := make(chan struct{})
	restoreSideEffectsRan := make(chan struct{})
	closeEntered := make(chan struct{})
	previousCloseBudgetMintHook := closeBudgetMintHook
	var closeEnteredOnce sync.Once
	closeBudgetMintHook = func() {
		if previousCloseBudgetMintHook != nil {
			previousCloseBudgetMintHook()
		}
		closeEnteredOnce.Do(func() { close(closeEntered) })
	}
	defer func() { closeBudgetMintHook = previousCloseBudgetMintHook }()

	// The observation point: close reaching its in-flight-restore join. Record
	// whether the cold restore's side effects had already run when close got
	// here. A close that walked past the restore records false.
	restoreDrainedAtJoin := make(chan bool, 1)
	root.subagents.testBeforeReconstructionWait = func() {
		drained := false
		select {
		case <-restoreSideEffectsRan:
			drained = true
		default:
		}
		select {
		case restoreDrainedAtJoin <- drained:
		default:
		}
	}
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "reconcile_lost_jobs" {
			close(restoreReady)
			<-releaseRestore
			close(restoreSideEffectsRan)
		}
		return nil
	}

	sendDone := make(chan delegateSendOutcome, 1)
	go func() {
		sendDone <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "race close with cold restore", 0)
	}()
	<-restoreReady
	closeDone := make(chan struct{})
	go func() {
		root.Close()
		close(closeDone)
	}()
	<-closeEntered
	// While the restore is held, close must not reach the join at all. Any
	// arrival here is recorded with the restore provably parked in its side
	// effects, so the observation is positive rather than an absence.
	select {
	case drained := <-restoreDrainedAtJoin:
		close(releaseRestore)
		<-sendDone
		<-closeDone
		t.Fatalf("parent Close reached its in-flight-restore join while the cold restore was still parked in its side effects (side effects drained: %v)", drained)
	case <-time.After(parentCloseColdRestoreJoinWindow):
	}
	close(releaseRestore)
	select {
	case drained := <-restoreDrainedAtJoin:
		if !drained {
			<-sendDone
			<-closeDone
			t.Fatal("parent Close reached its in-flight-restore join before the cold restore's side effects ran")
		}
	case <-time.After(30 * time.Second):
		<-sendDone
		<-closeDone
		t.Fatal("parent Close never reached its in-flight-restore join")
	}
	select {
	case <-closeDone:
	case <-time.After(30 * time.Second):
		t.Fatal("parent Close did not return after cold-restore side effects drained")
	}
	<-sendDone
}

func TestDelegateResourceRuntime_ParentCloseDoesNotWaitForFailedInlineResult(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return errors.New("injected cold restore failure before inline wait")
		}
		return nil
	}
	c := root.delegateController
	firstReservation, err := c.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart first delivery: %v", err)
	}
	first, err := c.CommitStart(firstReservation)
	if err != nil {
		t.Fatalf("CommitStart first delivery: %v", err)
	}
	firstPlans := finishDelegateDeliveryGeneration(t, c, first.lease, "generation one blocks inline result")
	if len(firstPlans.deliveries) != 1 {
		t.Fatalf("first delivery plans = %#v", firstPlans.deliveries)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sendDone := make(chan delegateSendOutcome, 1)
	go func() {
		sendDone <- (delegateRuntime{owner: root}).send(ctx, fixture.delegateID, "failed generation two", 60_000)
	}()
	// The failed-generation send has no dedicated completion signal -- it
	// queues behind the prior delivery under c.mu -- so this polls the
	// aggregate directly.
	testwait.Until(t, "failed generation queued behind prior delivery", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		aggregate := c.durable[fixture.delegateID]
		return aggregate != nil && aggregate.Generation == 2 && len(aggregate.PendingDeliveries) == 2
	})
	select {
	case outcome := <-sendDone:
		t.Fatalf("failed generation returned before prior delivery: %#v", outcome)
	default:
	}

	closeReachedReconstructionWait := make(chan struct{})
	root.subagents.testBeforeReconstructionWait = func() {
		close(closeReachedReconstructionWait)
	}
	closeDone := make(chan struct{})
	go func() {
		root.Close()
		close(closeDone)
	}()
	<-closeReachedReconstructionWait
	select {
	case <-closeDone:
	case <-time.After(parentCloseFailedInlineResultWindow):
		cancel()
		<-sendDone
		<-closeDone
		t.Fatal("parent Close waited for a failed generation's optional inline result")
	}
	cancel()
	<-sendDone
}

// A send failure publishes the adopted runtime to waiting rebuilders, while an
// earlier restore failure publishes its cause.
func TestDelegateSendFailurePublishesRestoredRuntimeAfterAdoption(t *testing.T) {
	type restored struct {
		sub *subagent
		err error
	}
	t.Run("unadopted restore failure publishes the cause", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		defer root.Close()
		wantErr := errors.New("injected cold restore failure")
		entered := make(chan struct{})
		releaseCtx, release := context.WithCancel(context.Background())
		defer release()
		root.cfg.testOnly.sessionInitFault = func(point string) error {
			if point == "builtin_agents" {
				close(entered)
				<-releaseCtx.Done()
				return wantErr
			}
			return nil
		}
		sendDone := make(chan delegateSendOutcome, 1)
		go func() {
			sendDone <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "unadopted failure", 0)
		}()
		select {
		case <-entered:
		case outcome := <-sendDone:
			release()
			t.Fatalf("send returned before reaching the restore failure hook: %+v", outcome.result)
		case <-time.After(testwait.Budget(t)):
			release()
			t.Fatal("send neither reached the restore failure hook nor returned")
		}
		_, pending, leader, err := root.subagents.beginReconstruction(fixture.childID)
		if err != nil || leader || pending == nil {
			release()
			t.Fatalf("join pending reconstruction = pending:%v leader:%v err:%v, want waiter", pending, leader, err)
		}
		waitDone := make(chan restored, 1)
		go func() {
			sub, waitErr := pending.Wait()
			waitDone <- restored{sub: sub, err: waitErr}
		}()
		release()
		outcome := testwait.Receive(t, "send failure outcome", sendDone)
		got := testwait.Receive(t, "restore failure publication", waitDone)
		if outcome.result.Err == nil || !errors.Is(outcome.result.Err, wantErr) {
			t.Fatalf("send outcome error = %v, want restore failure", outcome.result.Err)
		}
		if got.sub != nil || !errors.Is(got.err, wantErr) {
			t.Fatalf("waiter publication = child:%v err:%v, want restore failure", got.sub, got.err)
		}
	})
	t.Run("adopted execution failure publishes the runtime", func(t *testing.T) {
		fixture := newColdDelegateFixture(t, "")
		root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
		if err != nil {
			t.Fatalf("restore root: %v", err)
		}
		defer root.Close()
		entered := make(chan struct{})
		releaseCtx, release := context.WithCancel(context.Background())
		defer release()
		root.delegateRestoreBeforeSideEffects = func(*Session) {
			close(entered)
			<-releaseCtx.Done()
		}
		updateSessionTestConfig(root, func(cfg *testConfig) {
			cfg.delegateSendChildResolved = func(sub *subagent) {
				sub.mu.Lock()
				sub.driving = true
				sub.mu.Unlock()
			}
		})
		sendDone := make(chan delegateSendOutcome, 1)
		go func() {
			sendDone <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "adopted failure", 0)
		}()
		select {
		case <-entered:
		case outcome := <-sendDone:
			release()
			t.Fatalf("send returned before reaching the adopted failure hook: %+v", outcome.result)
		case <-time.After(testwait.Budget(t)):
			release()
			t.Fatal("send neither reached the adopted failure hook nor returned")
		}
		adopted := root.subagents.get(fixture.childID)
		if adopted == nil || adopted.sess == nil {
			release()
			t.Fatal("restored runtime was not admitted before the failure")
		}
		defer func() {
			adopted.mu.Lock()
			adopted.driving = false
			adopted.mu.Unlock()
		}()
		_, pending, leader, err := root.subagents.beginReconstruction(fixture.childID)
		if err != nil || leader || pending == nil {
			release()
			t.Fatalf("join pending reconstruction = pending:%v leader:%v err:%v, want waiter", pending, leader, err)
		}
		waitDone := make(chan restored, 1)
		go func() {
			sub, waitErr := pending.Wait()
			waitDone <- restored{sub: sub, err: waitErr}
		}()
		release()
		outcome := testwait.Receive(t, "adopted failure send outcome", sendDone)
		got := testwait.Receive(t, "adopted runtime publication", waitDone)
		if outcome.result.Err == nil {
			t.Fatal("adopted failure send reported no error")
		}
		if got.sub != adopted || got.err != nil {
			t.Fatalf("waiter publication = child:%p err:%v, want adopted runtime", got.sub, got.err)
		}
	})
}

func TestDelegateResourceRuntime_ConcurrentIdleSendsStartOneGeneration(t *testing.T) {
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)
	start := make(chan struct{})
	outcomes := make(chan delegateSendOutcome, 2)
	for _, message := range []string{"first", "second"} {
		go func() {
			<-start
			outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, message, 0)
		}()
	}
	close(start)
	first := <-outcomes
	second := <-outcomes
	<-entered
	c := root.delegateController
	c.mu.Lock()
	generation := c.durable[fixture.delegateID].Generation
	c.mu.Unlock()
	started := 0
	for _, outcome := range []delegateSendOutcome{first, second} {
		if outcome.result.Action == "started" && outcome.result.Err == nil {
			started++
		}
	}
	if generation != 1 || started != 1 {
		t.Fatalf("concurrent sends = generation:%d started:%d outcomes:%#v/%#v", generation, started, first.result, second.result)
	}
	close(release)
}

func TestDelegateResourceRuntime_CallerCannotWriteIntoUnfinishedRootToolRound(t *testing.T) {
	receiver := newDelegateAttentionTestSession(t)
	receiver.mu.Lock()
	receiver.state = SessionProcessing
	receiver.mu.Unlock()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.rootRuntime = receiver
	receiver.delegateController = c
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	plans := finishDelegateDeliveryGeneration(t, c, lease, "finished during caller tool round")

	if err := receiver.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute delivery plan: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(receiver.stateDir, receiver.id), receiver.id)
	if err != nil {
		t.Fatalf("read attention fold: %v", err)
	}
	if len(fold.Order) != 0 {
		t.Fatalf("delegate delivery appended into unfinished caller tool round: %#v", fold.Order)
	}
	if got := len(c.durable["dlg_target"].PendingDeliveries); got != 1 {
		t.Fatalf("pending deliveries = %d, want 1 until caller boundary fsync", got)
	}
}

func TestDelegateResourceRuntime_CallerNestedPersistsAtNextModelBoundary(t *testing.T) {
	receiver := newDelegateAttentionTestSession(t)
	receiver.mu.Lock()
	receiver.state = SessionProcessing
	receiver.mu.Unlock()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.rootRuntime = receiver
	receiver.delegateController = c
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	plans := finishDelegateDeliveryGeneration(t, c, lease, "nested caller delivery")
	if err := receiver.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("queue caller delivery: %v", err)
	}
	if err := receiver.flushPendingDelegateDeliveries(); err != nil {
		t.Fatalf("flush at model boundary: %v", err)
	}
	snapshot := receiver.delegateModelHistorySnapshot()
	if len(snapshot) != 1 || snapshot[0].AttentionID != delegateAttentionID(plans.deliveries[0].deliveryID) {
		t.Fatalf("next model-boundary history = %#v", snapshot)
	}
}

func TestDelegateResourceRuntime_CallerRootWaitsForToolRoundPersistence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	plan := finishDelegateDeliveryGeneration(t, c, lease, "inline caller delivery").deliveries[0]
	if _, err := deliverDelegatePacket(plan, nil); err != nil {
		t.Fatalf("handoff caller delivery: %v", err)
	}
	resolution := <-waiter.resolution
	fs := newDelegateToolResultBarrierFS()
	sess := newDelegateToolResultPersistenceSession(t, c, fs)
	fs.blockSync = true
	sess.queueDelegateDeliveryCommit("delegate-send", resolution.commit)
	done := make(chan error, 1)
	go func() { done <- appendDelegateToolResultFixture(sess, "delegate-send") }()
	select {
	case <-fs.syncEntered:
	case err := <-done:
		t.Fatalf("caller returned before tool-round persistence: %v", err)
	}
	if got := len(c.durable["dlg_target"].PendingDeliveries); got != 1 {
		t.Fatalf("pending caller delivery during fsync = %d, want 1", got)
	}
	close(fs.allowSync)
	if err := <-done; err != nil {
		t.Fatalf("append tool results: %v", err)
	}
	if got := len(c.durable["dlg_target"].PendingDeliveries); got != 0 {
		t.Fatalf("pending caller delivery after fsync = %d, want 0", got)
	}
}

func TestDelegateResourceRuntime_ModelHistorySnapshotRunsAfterControllerUnlock(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	runtime := attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
	claim, err := c.BeginModelRequest(delegateLease{delegateID: "dlg_target", generation: 1})
	if err != nil {
		t.Fatalf("BeginModelRequest: %v", err)
	}
	runtime.mu.Lock()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		_, _, err := c.CompleteModelRequest(claim, runtime.delegateModelHistorySnapshot(), replay.Scope{})
		done <- err
	}()
	<-started
	if !c.mu.TryLock() {
		runtime.mu.Unlock()
		t.Fatal("controller mutex remained held while history snapshot waited")
	}
	c.mu.Unlock()
	runtime.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("CompleteModelRequest: %v", err)
	}
}

func TestDelegateResourceRuntime_PendingSteerWinsAtTerminalBoundary(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "continue first"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	packet := delegateControllerReportedPacket("premature finish")
	continued, plans, err := c.prepareSettlementForTest(delegateLease{delegateID: "dlg_target", generation: 1}, &packet)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	if !continued || len(plans.updates) != 0 || c.durable["dlg_target"].Phase != delegatestore.PhaseRunning {
		t.Fatalf("pending-steer settlement = continued:%t plans:%#v phase:%s", continued, plans, c.durable["dlg_target"].Phase)
	}
}

func TestDelegateResourceRuntime_CommunicateSettlesExactlyOnce(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	packet := delegateControllerReportedPacket("done")
	continued, _, err := c.prepareSettlementForTest(lease, &packet)
	if err != nil || continued {
		t.Fatalf("BeginRunFinalization = continued:%t err:%v", continued, err)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "duplicate"}); err != nil {
		t.Fatalf("stale duplicate FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Generation != 1 || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted || len(aggregate.PendingDeliveries) != 1 {
		t.Fatalf("settled aggregate = %#v", aggregate)
	}
}

func TestDelegateResourceRuntime_CanonicalPacketReusedAcrossFinishReplayAndDelivery(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	const report = "Prepared findings\nparser.go:42\nExporter remains unchecked"
	output := communicateDefaultEnvelope("Prepared summary", map[string]any{"answer": "stable"})
	sess := newCompetingCommunicateSession(t, nil)
	execCommunicateCall(t, sess, "prepared-report", communicateArgsFor(nil, report, output))
	reply, _ := sess.communicatedReply()
	endedAt := time.Date(2026, 8, 14, 12, 15, 0, 0, time.UTC)
	inputs := delegateTerminalRunInputs{session: sess, result: reply, endedAt: endedAt}
	inputs.captureCommunicateReport(sess)
	finish := delegateFinishFromRun(inputs)
	want := delegatetree.CloneTerminalPacket(*finish.packet)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if continued, _, err := c.prepareSettlementForTest(lease, finish.packet); err != nil || continued {
		t.Fatalf("BeginRunFinalization = continued:%t err:%v", continued, err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	restarted, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         reopened,
		rootSessionID: "root-session",
		now:           c.now,
	})
	if err != nil {
		t.Fatalf("reopen controller: %v", err)
	}
	if _, err := restarted.Reconcile(emptyDelegateReconcileEvidence(restarted)); err != nil {
		t.Fatalf("reconcile prepared terminal: %v", err)
	}
	aggregate := restarted.durable["dlg_target"]
	if aggregate.PreparedTerminal != nil || len(aggregate.PendingDeliveries) != 1 {
		t.Fatalf("replayed terminal state = %#v", aggregate)
	}
	if aggregate.LatestOutcome == nil || !aggregate.LatestOutcome.EndedAt.Equal(endedAt) {
		t.Fatalf("replayed reported outcome = %#v, want ended_at %s", aggregate.LatestOutcome, endedAt)
	}
	if got := aggregate.PendingDeliveries[0].Packet; !reflect.DeepEqual(got, want) {
		t.Fatalf("delivered packet = %#v, want prepared packet %#v", got, want)
	}
	if aggregate.Generation != 1 || aggregate.PendingDeliveries[0].Generation != 1 || aggregate.PendingDeliveries[0].DeliveryID != "dlg_target/delivery/1" {
		t.Fatalf("reconcile changed generation or identity: %#v", aggregate)
	}
	assertDelegateReportMessage(t, delegateFinish{packet: &aggregate.PendingDeliveries[0].Packet}, report, output)
	events, err := reopened.Load()
	if err != nil {
		t.Fatalf("load terminal events: %v", err)
	}
	prepared := 0
	for _, event := range events {
		if event.Kind != delegatestore.EventDelegateTerminalPrepared {
			continue
		}
		prepared++
		if !reflect.DeepEqual(event.TerminalPrepared.Packet, want) {
			t.Fatalf("prepared event packet = %#v, want %#v", event.TerminalPrepared.Packet, want)
		}
	}
	if prepared != 1 {
		t.Fatalf("terminal prepared event count = %d, want 1", prepared)
	}

	t.Run("typed exhaustion replay", func(t *testing.T) {
		controller, replayPath := newDelegateControllerTestHarness(t, 1, 1)
		seedDelegateControllerRunning(t, controller, "dlg_exhausted", "")
		exhausted := delegateFinishFromRun(delegateTerminalRunInputs{
			runErr: &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 23, Resumable: false},
		})
		lease := delegateLease{delegateID: "dlg_exhausted", generation: 1}
		if _, err := controller.FinishGeneration(lease, exhausted); err != nil {
			t.Fatalf("FinishGeneration exhaustion: %v", err)
		}
		if err := controller.store.Close(); err != nil {
			t.Fatalf("close exhaustion store: %v", err)
		}
		replayedStore, err := delegatestore.Open(replayPath)
		if err != nil {
			t.Fatalf("reopen exhaustion store: %v", err)
		}
		t.Cleanup(func() { _ = replayedStore.Close() })
		replayedController, err := openDelegateTreeController(delegateTreeControllerConfig{
			store:         replayedStore,
			rootSessionID: "root-session",
			now:           controller.now,
		})
		if err != nil {
			t.Fatalf("reopen exhaustion controller: %v", err)
		}
		if _, err := replayedController.Reconcile(emptyDelegateReconcileEvidence(replayedController)); err != nil {
			t.Fatalf("reconcile prepared exhaustion: %v", err)
		}
		aggregate := replayedController.durable["dlg_exhausted"]
		if aggregate.Resumable || aggregate.Phase != delegatestore.PhaseClosed || aggregate.NotResumableReason != "turn_budget_exhausted" {
			t.Fatalf("replayed exhaustion lifecycle = phase:%s resumable:%t reason:%q", aggregate.Phase, aggregate.Resumable, aggregate.NotResumableReason)
		}
		assertDelegateExhaustionJSON(t, aggregate.LatestOutcome, string(exhaustedBudgetTurns), 23, false)
		if len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, *exhausted.packet) {
			t.Fatalf("replayed exhaustion delivery = %#v, want canonical packet %#v", aggregate.PendingDeliveries, exhausted.packet)
		}
		assertLastDelegateBatchKinds(t, replayPath, delegatestore.EventDelegateTerminalPrepared, delegatestore.EventDelegateRunFinished, delegatestore.EventDelegateResumabilityClosed)
	})

	t.Run("cancellation replay", func(t *testing.T) {
		controller, replayPath := newDelegateControllerTestHarness(t, 1, 1)
		seedDelegateControllerRunning(t, controller, "dlg_cancelled", "")
		endedAt := time.Date(2026, 8, 14, 12, 30, 0, 0, time.UTC)
		cancelled := delegateFinishFromRun(delegateTerminalRunInputs{runErr: context.Canceled, endedAt: endedAt})
		lease := delegateLease{delegateID: "dlg_cancelled", generation: 1}
		if _, err := controller.FinishGeneration(lease, cancelled); err != nil {
			t.Fatalf("FinishGeneration cancellation: %v", err)
		}
		if err := controller.store.Close(); err != nil {
			t.Fatalf("close cancellation store: %v", err)
		}
		replayedStore, err := delegatestore.Open(replayPath)
		if err != nil {
			t.Fatalf("reopen cancellation store: %v", err)
		}
		t.Cleanup(func() { _ = replayedStore.Close() })
		replayedController, err := openDelegateTreeController(delegateTreeControllerConfig{
			store:         replayedStore,
			rootSessionID: "root-session",
			now:           controller.now,
		})
		if err != nil {
			t.Fatalf("reopen cancellation controller: %v", err)
		}
		if _, err := replayedController.Reconcile(emptyDelegateReconcileEvidence(replayedController)); err != nil {
			t.Fatalf("reconcile prepared cancellation: %v", err)
		}
		aggregate := replayedController.durable["dlg_cancelled"]
		if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCancelled || aggregate.LatestOutcome.Reason != "cancelled" || !aggregate.LatestOutcome.EndedAt.Equal(endedAt) || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable {
			t.Fatalf("replayed cancellation = %#v", aggregate)
		}
		if len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, *cancelled.packet) {
			t.Fatalf("replayed cancellation delivery = %#v, want canonical packet %#v", aggregate.PendingDeliveries, cancelled.packet)
		}
	})
}

func TestDelegateResourceRuntime_CanonicalInlineDeliveryPreservesPacketSemantics(t *testing.T) {
	t.Run("typed exhaustion", func(t *testing.T) {
		finish := delegateFinishFromRun(delegateTerminalRunInputs{
			runErr: &budgetExhaustionError{Budget: exhaustedBudgetToolRounds, Limit: 17, Resumable: true},
		})
		result := runDelegateInlinePacket(t, finish)
		if result.Status != jobstore.StatusExhausted || result.Reason != "tool_round_budget_exhausted" || result.ExhaustionBudget != string(exhaustedBudgetToolRounds) || result.ExhaustionLimit != 17 || result.Resumable == nil || !*result.Resumable {
			t.Fatalf("inline typed exhaustion = %#v", result)
		}
	})

	t.Run("explicit null", func(t *testing.T) {
		finish := delegateFinishFromRun(delegateTerminalRunInputs{
			result:                  "explicit null",
			communicated:            true,
			structuredResult:        json.RawMessage(`null`),
			structuredResultPresent: true,
		})
		result := runDelegateInlinePacket(t, finish)
		marshaled, err := marshalDelegateSendResult(result, 64*1024)
		if err != nil {
			t.Fatalf("marshal inline result: %v", err)
		}
		state, ok := marshaled.(toolpkg.StateResult)
		if !ok {
			t.Fatalf("marshaled inline result type = %T", marshaled)
		}
		raw, err := json.Marshal(state.State)
		if err != nil {
			t.Fatalf("marshal inline state: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode inline state: %v", err)
		}
		structured, present := decoded["structured_result"]
		if !present || structured != nil || decoded["structured_result_valid"] != true {
			t.Fatalf("inline explicit-null state = %s", raw)
		}
	})

	t.Run("invalid structured result", func(t *testing.T) {
		finish := delegateFinishFromRun(delegateTerminalRunInputs{
			result:       "missing structured result",
			communicated: true,
			descriptor: delegatestore.Descriptor{
				ResultSchema: json.RawMessage(`{"type":"object","required":["answer"]}`),
			},
		})
		result := runDelegateInlinePacket(t, finish)
		if !result.StructuredResultValidSet || result.StructuredResultValid || result.StructuredResultReason != "schema_result_missing" {
			t.Fatalf("inline invalid structured result = %#v", result)
		}
	})

	t.Run("operational metadata", func(t *testing.T) {
		startedAt := time.Date(2026, 8, 14, 8, 0, 0, 0, time.UTC)
		endedAt := startedAt.Add(90 * time.Second)
		activityAt := endedAt.Add(-2 * time.Second)
		finish := delegateFinishFromRun(delegateTerminalRunInputs{
			session:      &Session{comm: communicateResult{phase: commBoundarySettled}},
			result:       "complete",
			communicated: true,
			descriptor: delegatestore.Descriptor{
				Task:              "verify the runtime",
				Description:       "runtime verifier",
				AgentType:         "reviewer",
				RequestedModel:    "fast",
				ResolvedProfileID: "openai",
				ResolvedModel:     "gpt-5.6",
				Config:            schema.ConfigSnapshot{ReasoningEffort: "high"},
			},
			startedAt:        startedAt,
			endedAt:          endedAt,
			latestActivityAt: activityAt,
			usage: schema.CumulativeUsage{
				InputTokens:     101,
				OutputTokens:    29,
				CacheReadTokens: 7,
				TotalTokens:     130,
			},
			worktree: &delegateWorktreeReport{
				Path:    "/repo/.worktrees/dlg_target",
				Branch:  "delegate/dlg_target",
				HeadSHA: "abc123",
				Ahead:   4,
				Dirty:   true,
			},
		})
		finish.packet.Warnings = []string{"worktree validation retained"}
		marshaled, err := marshalDelegateSendResult(runDelegateInlinePacket(t, finish), 64*1024)
		if err != nil {
			t.Fatalf("marshal inline operational metadata: %v", err)
		}
		state := stableToolStateMap(t, marshaled)
		wantScalars := map[string]any{
			"task":                "verify the runtime",
			"description":         "runtime verifier",
			"agent_type":          "reviewer",
			"requested_model":     "fast",
			"resolved_profile_id": "openai",
			"resolved_model":      "gpt-5.6",
			"reasoning_effort":    "high",
			"run_started_at":      startedAt.Format(time.RFC3339Nano),
			"run_ended_at":        endedAt.Format(time.RFC3339Nano),
			"latest_activity_at":  activityAt.Format(time.RFC3339Nano),
		}
		for key, want := range wantScalars {
			if got := state[key]; got != want {
				t.Fatalf("inline metadata[%q] = %#v, want %#v; state=%#v", key, got, want, state)
			}
		}
		if got := state["warnings"]; !reflect.DeepEqual(got, []any{"worktree validation retained"}) {
			t.Fatalf("inline warnings = %#v", got)
		}
		usage, ok := state["cumulative_usage"].(map[string]any)
		if !ok || usage["input_tokens"] != float64(101) || usage["output_tokens"] != float64(29) || usage["cache_read_tokens"] != float64(7) || usage["total_tokens"] != float64(130) {
			t.Fatalf("inline cumulative usage = %#v", state["cumulative_usage"])
		}
		worktree, ok := state["worktree"].(map[string]any)
		if !ok || worktree["path"] != "/repo/.worktrees/dlg_target" || worktree["branch"] != "delegate/dlg_target" || worktree["head_sha"] != "abc123" || worktree["ahead_commits"] != float64(4) || worktree["dirty"] != true {
			t.Fatalf("inline worktree = %#v", state["worktree"])
		}
	})
}

func TestDelegateResourceRuntime_GenericStopUsesCanonicalFinish(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "stop-hook-ran")
	pluginDir := writeStableOnceBlockingStopPlugin(t, marker)
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.PluginDirs = []string{pluginDir}
		// The Stop hook intentionally writes a marker outside private scratch.
		// Declare that mutating fixture scope instead of weakening the read-only
		// role floor for a hook side effect.
		descriptor.ToolNameCeiling = append(descriptor.ToolNameCeiling, "write_file")
	})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("before generic Stop continuation") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("after generic Stop continuation") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "run Stop hook", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	if outcome.result.Err != nil || outcome.result.Status != jobstore.StatusCompleted || !strings.Contains(outcome.result.Output, "before generic Stop continuation") {
		t.Fatalf("stable generic Stop outcome = %#v", outcome.result)
	}
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("generic Stop provider requests = %d, want one blocked continuation", got)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("Stop hook marker: %v", err)
	}
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatalf("load canonical finish: %v", err)
	}
	var packet *delegatestore.TerminalPacket
	for i := range events {
		if events[i].DelegateID == fixture.delegateID && events[i].TerminalPrepared != nil {
			value := events[i].TerminalPrepared.Packet
			packet = &value
		}
	}
	if packet == nil || !strings.Contains(string(packet.Message), "before generic Stop continuation") {
		t.Fatalf("generic Stop canonical packet = %#v", packet)
	}
}

func TestDelegateResourceRuntime_PositiveStopWaitKeepsReconciliationDriverAlive(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	waitCtx := newDelegateStopWaitBarrierContext()
	result := make(chan stableJobStopInvocation, 1)
	go func() {
		value, err := jobStopTool(waitCtx, harness.root, map[string]any{
			"job_id":      harness.fixture.delegateID,
			"max_wait_ms": 60_000,
		}, jobToolResultDefaultMaxChar)
		result <- stableJobStopInvocation{value: value, err: err}
	}()
	select {
	case invocation := <-result:
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatalf("positive stable stop returned before entering its wait: %#v, %v", invocation.value, invocation.err)
	case <-waitCtx.entered:
	}
	stop := currentDelegateStop(t, harness.root.delegateController)
	harness.root.delegateController.mu.Lock()
	driver := stop.driver
	harness.root.delegateController.mu.Unlock()
	if driver == nil {
		t.Fatal("stable stop has no reconciliation driver")
	}
	waitCtx.cancel()
	invocation := <-result
	assertStableStopPending(t, invocation, harness.fixture.delegateID)
	harness.release()
	waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
	select {
	case <-stop.done:
	case <-driver.done:
		select {
		case <-stop.done:
		default:
			t.Fatal("request wait cancellation ended reconciliation before durable stop completion")
		}
	}
	assertStableStopDurableCompletion(t, harness.root.delegateController, harness.fixture.delegateID)
}

func TestDelegateResourceRuntime_StableStopActiveCompletionReportsCancelledByRequest(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	finalStatePublished := make(chan struct{})
	releaseFinalization := make(chan struct{})
	sub := harness.root.subagents.get(harness.fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatal("stable stop harness has no child Session")
	}
	if appended, err := sub.sess.appendDelegateNotificationDurably("attention-before-stop", "stop must discard this pending attention"); err != nil || !appended {
		t.Fatalf("append pending stop attention: appended=%t err=%v", appended, err)
	}
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentAfterFinalStatePublish = func(*subagent) {
			close(finalStatePublished)
			<-releaseFinalization
		}
	})
	waitCtx := newDelegateStopWaitBarrierContext()
	result := make(chan stableJobStopInvocation, 1)
	go func() {
		value, err := jobStopTool(waitCtx, harness.root, map[string]any{
			"job_id":      harness.fixture.delegateID,
			"max_wait_ms": 60_000,
		}, jobToolResultDefaultMaxChar)
		result <- stableJobStopInvocation{value: value, err: err}
	}()
	select {
	case invocation := <-result:
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatalf("positive stable stop returned before entering its wait: %#v, %v", invocation.value, invocation.err)
	case <-waitCtx.entered:
	}
	harness.release()
	<-finalStatePublished
	select {
	case invocation := <-result:
		t.Fatalf("positive stable stop returned before canonical finish fsync: %#v, %v", invocation.value, invocation.err)
	default:
	}
	close(releaseFinalization)
	invocation := <-result
	assertStableStopCompleted(t, invocation, harness.fixture.delegateID, delegateLifecycleRunning, "cancelled_by_request")
	assertStableStopDurableCompletion(t, harness.root.delegateController, harness.fixture.delegateID)
	harness.root.delegateController.mu.Lock()
	aggregate := harness.root.delegateController.durable[harness.fixture.delegateID]
	harness.root.delegateController.mu.Unlock()
	if aggregate == nil {
		t.Fatal("stable stop dropped the delegate from the journal")
	}
	if _, resolved := aggregate.ResolvedAttention["attention-before-stop"]; !resolved {
		t.Fatal("stable stop did not record the discarded attention's resolution in delegatestore")
	}
	for _, row := range aggregate.PendingAttention {
		if row.AttentionID == "attention-before-stop" {
			t.Fatal("stable stop left the discarded attention pending in delegatestore")
		}
	}
	if aggregate.NeedsAttention {
		t.Fatal("stable stop left the delegate needing attention")
	}
}

// TestDelegateResourceRuntime_StableStopReportsActorAndResumability proves kata
// tpb0's job_stop enrichment end to end: the completed stop result names the
// cancelling actor and the delegate's resumable classification, both in the
// structured State and in the human-readable Output text a caller actually
// reads.
func TestDelegateResourceRuntime_StableStopReportsActorAndResumability(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	waitCtx := newDelegateStopWaitBarrierContext()
	result := make(chan stableJobStopInvocation, 1)
	go func() {
		value, err := jobStopTool(waitCtx, harness.root, map[string]any{
			"job_id":      harness.fixture.delegateID,
			"max_wait_ms": 60_000,
		}, jobToolResultDefaultMaxChar)
		result <- stableJobStopInvocation{value: value, err: err}
	}()
	select {
	case invocation := <-result:
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatalf("positive stable stop returned before entering its wait: %#v, %v", invocation.value, invocation.err)
	case <-waitCtx.entered:
	}
	harness.release()
	invocation := <-result
	assertStableStopCompleted(t, invocation, harness.fixture.delegateID, delegateLifecycleRunning, "cancelled_by_request")

	state := stableJobStopState(t, invocation)
	wantActor := "root session " + harness.root.id
	if state.RequestedBy != wantActor {
		t.Fatalf("job_stop requested_by = %q, want %q", state.RequestedBy, wantActor)
	}
	if state.Resumable == nil || !*state.Resumable {
		t.Fatalf("job_stop resumable = %#v, want true for a fresh delegate", state.Resumable)
	}

	invoked, ok := invocation.value.(toolpkg.StateResult)
	if !ok {
		t.Fatalf("job_stop value = %T, want tool.StateResult", invocation.value)
	}
	if !strings.Contains(invoked.Output, "requested by: "+wantActor) {
		t.Fatalf("job_stop human-readable output missing the cancelling actor: %q", invoked.Output)
	}
	if !strings.Contains(invoked.Output, "resumable: yes") {
		t.Fatalf("job_stop human-readable output missing the resumable classification: %q", invoked.Output)
	}
}

func TestDelegateResourceRuntime_StableStopIdleCompletionReportsAlreadyIdle(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root := restoreSupervisionRoot(t, fixture, nil)
	value, err := jobStopTool(context.Background(), root, map[string]any{
		"job_id":      fixture.delegateID,
		"max_wait_ms": 60_000,
	}, jobToolResultDefaultMaxChar)
	invocation := stableJobStopInvocation{value: value, err: err}
	assertStableStopCompleted(t, invocation, fixture.delegateID, delegateLifecycleIdle, "already_idle")
	assertStableIdleStopDurableCompletion(t, root.delegateController, fixture.delegateID)
}

func TestDelegateResourceRuntime_StableStopTimeoutReportsStopRequested(t *testing.T) {
	clock := agenttest.NewFakeClock()
	harness := newStableStopRuntimeHarnessWithClock(t, clock)
	waitCtx := newDelegateStopWaitBarrierContext()
	result := make(chan stableJobStopInvocation, 1)
	go func() {
		value, err := jobStopTool(waitCtx, harness.root, map[string]any{
			"job_id":      harness.fixture.delegateID,
			"max_wait_ms": minJobBlockTimeoutMS,
		}, jobToolResultDefaultMaxChar)
		result <- stableJobStopInvocation{value: value, err: err}
	}()
	select {
	case invocation := <-result:
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatalf("positive stable stop returned before entering its wait: %#v, %v", invocation.value, invocation.err)
	case <-waitCtx.entered:
	}
	stop := currentDelegateStop(t, harness.root.delegateController)
	clock.Advance(time.Duration(minJobBlockTimeoutMS) * time.Millisecond)
	assertStableStopPending(t, <-result, harness.fixture.delegateID)
	harness.release()
	waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
	<-stop.done
	assertStableStopDurableCompletion(t, harness.root.delegateController, harness.fixture.delegateID)
}

func TestDelegateResourceRuntime_StableStopRetryPreservesAdmissionClassification(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	finalStatePublished := make(chan struct{})
	releaseFinalization := make(chan struct{})
	var releaseFinalizationOnce sync.Once
	releaseFinalizationNow := func() { releaseFinalizationOnce.Do(func() { close(releaseFinalization) }) }
	sub := harness.root.subagents.get(harness.fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatal("stable stop harness has no child Session")
	}
	controller := harness.root.delegateController
	lease := delegateLease{delegateID: harness.fixture.delegateID, generation: 1}
	work, err := controller.BeginShellWork(lease)
	if err != nil {
		t.Fatalf("hold admitted descendant work: %v", err)
	}
	t.Cleanup(func() {
		_ = controller.AbortShellWork(work)
		releaseFinalizationNow()
	})
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentAfterFinalStatePublish = func(*subagent) {
			close(finalStatePublished)
			<-releaseFinalization
		}
	})

	first, err := jobStopTool(context.Background(), harness.root, map[string]any{
		"job_id": harness.fixture.delegateID,
	}, jobToolResultDefaultMaxChar)
	assertStableStopPending(t, stableJobStopInvocation{value: first, err: err}, harness.fixture.delegateID)
	stop := currentDelegateStop(t, controller)
	harness.release()
	<-finalStatePublished
	if _, err := controller.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("finish exact stopped generation before retry: %v", err)
	}

	second, err := jobStopTool(context.Background(), harness.root, map[string]any{
		"job_id": harness.fixture.delegateID,
	}, jobToolResultDefaultMaxChar)
	assertStableStopPending(t, stableJobStopInvocation{value: second, err: err}, harness.fixture.delegateID)
	if err := controller.AbortShellWork(work); err != nil {
		t.Fatalf("release admitted descendant work: %v", err)
	}
	releaseFinalizationNow()
	waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
	<-stop.done
	assertStableStopDurableCompletion(t, controller, harness.fixture.delegateID)
}

func TestDelegateResourceRuntime_TransientDriverFailureCanBeRetried(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	transcriptPath := transcriptPath(harness.fixture.stateDir, harness.fixture.childID)
	backupPath := transcriptPath + ".driver-retry"
	if err := os.Rename(transcriptPath, backupPath); err != nil {
		t.Fatalf("hide transcript from first driver: %v", err)
	}
	if err := os.Mkdir(transcriptPath, 0o700); err != nil {
		t.Fatalf("replace transcript with directory: %v", err)
	}
	var restoreOnce sync.Once
	restoreTranscript := func() {
		restoreOnce.Do(func() {
			_ = os.Remove(transcriptPath)
			_ = os.Rename(backupPath, transcriptPath)
		})
	}
	t.Cleanup(restoreTranscript)

	first, err := jobStopTool(context.Background(), harness.root, map[string]any{
		"job_id": harness.fixture.delegateID,
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		restoreTranscript()
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatalf("first stable stop request: %v", err)
	}
	assertStableStopPending(t, stableJobStopInvocation{value: first}, harness.fixture.delegateID)
	stop := currentDelegateStop(t, harness.root.delegateController)
	<-stop.driver.done
	harness.root.delegateController.mu.Lock()
	firstDriver := stop.driver
	firstErr := firstDriver.err
	harness.root.delegateController.mu.Unlock()
	if firstErr == nil {
		restoreTranscript()
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatal("first reconciliation driver did not report the transcript evidence failure")
	}
	restoreTranscript()

	second, err := jobStopTool(context.Background(), harness.root, map[string]any{
		"job_id": harness.fixture.delegateID,
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatalf("retry stable stop request: %v", err)
	}
	assertStableStopPending(t, stableJobStopInvocation{value: second}, harness.fixture.delegateID)
	harness.root.delegateController.mu.Lock()
	retriedDriver := stop.driver
	harness.root.delegateController.mu.Unlock()
	if retriedDriver == firstDriver {
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatal("retry kept the completed failed driver instead of starting one new exact driver")
	}
	harness.release()
	waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
	<-stop.done
	assertStableStopDurableCompletion(t, harness.root.delegateController, harness.fixture.delegateID)
}

func TestDelegateResourceRuntime_RootStoreCloseJoinsReconciliationDriver(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root := restoreSupervisionRoot(t, fixture, nil)
	result, _, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.delegateRootSessionID), fixture.delegateID)
	if err != nil {
		t.Fatalf("seed stable stop: %v", err)
	}
	stop := root.delegateController.stopForResult(result)
	driverErr := errors.New("driver did not finish cleanly")
	root.delegateController.mu.Lock()
	stop.driver = &delegateStopDriver{done: make(chan struct{}), err: driverErr}
	root.delegateController.stopDriver = stop.driver
	close(stop.driver.done)
	root.delegateController.mu.Unlock()
	if err := root.closeOwnedDelegateStore(); !errors.Is(err, driverErr) {
		t.Fatalf("root store close ignored its reconciliation driver result: %v", err)
	}
	if _, _, _, err := root.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(root.delegateRootSessionID), fixture.delegateID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("stable stop retry crossed the root store-close fence: %v", err)
	}
	root.delegateController.mu.Lock()
	stop.driver.err = nil
	root.delegateController.mu.Unlock()
	if err := root.closeOwnedDelegateStore(); err != nil {
		t.Fatalf("close root delegate store after stop: %v", err)
	}
}

func TestDelegateResourceRuntime_ZeroWaitReturnsAfterRequestFsync(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	value, err := jobStopTool(context.Background(), harness.root, map[string]any{
		"job_id":      harness.fixture.delegateID,
		"max_wait_ms": 0,
	}, jobToolResultDefaultMaxChar)
	if err != nil {
		harness.release()
		waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
		t.Fatalf("zero-wait stable job_stop: %v", err)
	}
	invocation := stableJobStopInvocation{value: value, err: err}
	assertStableStopPending(t, invocation, harness.fixture.delegateID)
	controller := harness.root.delegateController
	controller.mu.Lock()
	aggregate := controller.durable[harness.fixture.delegateID]
	requestSeq := aggregate.PendingStopSeq
	open := aggregate.CurrentRunOpen
	stop := controller.stop
	controller.mu.Unlock()
	if requestSeq == 0 || !open || stop == nil || stop.requestSeq != requestSeq {
		t.Fatalf("zero-wait stop returned without durable request: seq=%d open=%t stop=%#v", requestSeq, open, stop)
	}
	events, err := controller.store.Load()
	if err != nil {
		t.Fatalf("load stop request: %v", err)
	}
	found := false
	for _, event := range events {
		if event.Seq == requestSeq && event.SubtreeStopRequested != nil {
			found = true
		}
	}
	if !found {
		t.Fatalf("zero-wait stop request %d was not fsynced", requestSeq)
	}
	harness.release()
	waitForStableSupervisionRun(t, harness.root, harness.fixture.childID)
	<-stop.done
}

type stableJobStopInvocation struct {
	value any
	err   error
}

type stableStopRuntimeHarness struct {
	root    *Session
	fixture coldDelegateFixture
	release func()
}

func newStableStopRuntimeHarness(t *testing.T) stableStopRuntimeHarness {
	return newStableStopRuntimeHarnessWithClock(t, nil)
}

func newStableStopRuntimeHarnessWithClock(t *testing.T, clock *agenttest.FakeClock) stableStopRuntimeHarness {
	t.Helper()
	fixture := newColdDelegateFixture(t, "")
	entered := make(chan struct{})
	releaseProvider := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseProvider) }) }
	t.Cleanup(release)
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		close(entered)
		<-releaseProvider
		return agenttest.FinalResponse("provider released after stop")
	}})
	root := restoreSupervisionRoot(t, fixture, clock)
	started := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "block for stop", 0)
	if started.result.Err != nil {
		t.Fatalf("start stable delegate: %v", started.result.Err)
	}
	<-entered
	return stableStopRuntimeHarness{root: root, fixture: fixture, release: release}
}

func currentDelegateStop(t *testing.T, controller *delegateTreeController) *delegateStopState {
	t.Helper()
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if controller.stop == nil {
		t.Fatal("stable stop was not durably admitted")
	}
	return controller.stop
}

// awaitDelegateStopAdmission blocks until the controller durably admits a
// subtree stop and returns that stop. A test that goes on to trigger
// settlement (FinishGeneration, releasing the provider) MUST hold the stop it
// captured here rather than reading controller.stop back afterwards: the
// reconcile driver clears controller.stop the instant the stop settles, so the
// later read races the completion it is waiting for.
func awaitDelegateStopAdmission(t *testing.T, controller *delegateTreeController) *delegateStopState {
	t.Helper()
	var stop *delegateStopState
	testwait.Until(t, "stable stop admission", func() bool {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		stop = controller.stop
		return stop != nil
	})
	return stop
}

func stableJobStopState(t *testing.T, invocation stableJobStopInvocation) jobStopResult {
	t.Helper()
	if invocation.err != nil {
		t.Fatalf("stable job_stop: %v", invocation.err)
	}
	result, ok := invocation.value.(toolpkg.StateResult)
	if !ok {
		t.Fatalf("stable job_stop value = %T, want tool.StateResult", invocation.value)
	}
	state, ok := result.State.(jobStopResult)
	if !ok {
		t.Fatalf("stable job_stop state = %T, want jobStopResult", result.State)
	}
	return state
}

func assertStableStopPending(t *testing.T, invocation stableJobStopInvocation, delegateID string) {
	t.Helper()
	state := stableJobStopState(t, invocation)
	if state.ID != delegateID || state.JobID != delegateID || state.Type != "delegate" || state.Outcome != "stop_requested" || state.Status != string(jobstore.StatusRunning) || state.PreviousStatus != string(delegateLifecycleRunning) {
		t.Fatalf("pending stable stop = %#v", state)
	}
}

func assertStableStopCompleted(t *testing.T, invocation stableJobStopInvocation, delegateID string, previous delegateLifecycle, outcome string) {
	t.Helper()
	state := stableJobStopState(t, invocation)
	if state.ID != delegateID || state.JobID != delegateID || state.Type != "delegate" || state.Outcome != outcome || state.Status != string(delegateLifecycleIdle) || state.PreviousStatus != string(previous) {
		t.Fatalf("completed stable stop = %#v", state)
	}
}

func assertStableStopDurableCompletion(t *testing.T, controller *delegateTreeController, delegateID string) {
	t.Helper()
	assertStableStopDurableCompletionState(t, controller, delegateID, true)
}

func assertStableIdleStopDurableCompletion(t *testing.T, controller *delegateTreeController, delegateID string) {
	t.Helper()
	assertStableStopDurableCompletionState(t, controller, delegateID, false)
}
