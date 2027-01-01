package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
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
//   - agent/internal/transcriptview/job.go, transcript_render_test.go, and
//     delegate_resource_readonly_test.go may decode historical activation IDs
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
