package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/llm"
)

type recordingArtifactStore struct {
	closeCount atomic.Int32
	onClose    func()
}

type fakeArtifactStore struct {
	puts   [][]byte
	ref    string
	putErr error
}

func newFakeArtifactStore() *fakeArtifactStore {
	return &fakeArtifactStore{ref: "artifact:abc"}
}

func (s *fakeArtifactStore) Put(data []byte) (string, error) {
	s.puts = append(s.puts, append([]byte(nil), data...))
	if s.putErr != nil {
		return "", s.putErr
	}
	return s.ref, nil
}

func (s *fakeArtifactStore) Open(string) (*os.File, error) {
	return nil, errors.New("not implemented")
}

func (s *fakeArtifactStore) Close() error { return nil }

func (s *recordingArtifactStore) Put([]byte) (string, error) {
	return "", errors.New("not implemented")
}

func (s *recordingArtifactStore) Open(string) (*os.File, error) {
	return nil, errors.New("not implemented")
}

func (s *recordingArtifactStore) Close() error {
	s.closeCount.Add(1)
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}

func installArtifactStoreFactory(t *testing.T, factory func() (artifactStore, error)) {
	t.Helper()
	testswap.Swap(t, &sessionArtifactStoreFactory, factory)
}

func installFailingArtifactStoreFactory(t *testing.T, err error) {
	t.Helper()
	installArtifactStoreFactory(t, func() (artifactStore, error) {
		return nil, err
	})
}

func installRecordingArtifactStore(t *testing.T) *recordingArtifactStore {
	t.Helper()
	store := &recordingArtifactStore{}
	installArtifactStoreFactory(t, func() (artifactStore, error) {
		return store, nil
	})
	return store
}

func replaceRootArtifactStore(t *testing.T, root *Session, store artifactStore) {
	t.Helper()
	if root.artifactStore == nil {
		t.Fatal("root has no artifact store")
	}
	if err := root.artifactStore.Close(); err != nil {
		t.Fatalf("close original root store: %v", err)
	}
	// Keep cfg.artifactStore nil deliberately: production child wiring must copy
	// the Session field, not rely on a test-preloaded child config.
	root.artifactStore = store
	root.ownsArtifactStore = true
}

func newArtifactTestRoot(t *testing.T) *Session {
	t.Helper()
	return newSession(t,
		withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("child done") }),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			StateDir:         t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}),
	)
}

func newRecordingArtifactRoot(t *testing.T) (*Session, *recordingArtifactStore) {
	t.Helper()
	root := newArtifactTestRoot(t)
	store := &recordingArtifactStore{}
	replaceRootArtifactStore(t, root, store)
	return root, store
}

func spawnArtifactTestChild(t *testing.T, root *Session) *Session {
	t.Helper()
	childID := spawnRuntimeAgent(t, root, delegateArgs{Task: "child task"})
	child := root.getSub(childID)
	if child == nil || child.sess == nil {
		t.Fatal("production child was not tracked")
	}
	return child.sess
}

func execArtifactTool(t *testing.T, toolName, callID string, exec func() (any, error), store artifactStore) (tool.ExecResult, events.ToolCallEndData) {
	t.Helper()
	sess, stop := imageToolSession(t, toolName, exec)
	replaceRootArtifactStore(t, sess, store)
	res := sess.execTool(context.Background(), llm.ToolCallData{ID: callID, Name: toolName, Arguments: []byte(`{}`)}, "")
	return res, toolCallEndData(t, stop(), callID)
}

func artifactRestoreMeta(t *testing.T) schema.SessionMeta {
	t.Helper()
	id, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	return schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2"}
}

func artifactRestoreConfig(t *testing.T, stateDir string) RestoreSessionConfig {
	t.Helper()
	return RestoreSessionConfig{
		StateDir: stateDir,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
		deferRestoreSideEffects: true,
	}
}

func newArtifactTestClient() *llm.Client {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	return client
}

// A temp dir that is gone must not cost the session its retention when the
// user cache dir can serve: the store tries the cache dir only after the temp
// dir fails, which is what a dead inherited TMPDIR produces.
func TestSessionArtifactStoreFallsBackPastADeadTempDir(t *testing.T) {
	cache := t.TempDir()
	testswap.Swap(t, &sessionArtifactStoreCacheDir, func() (string, error) { return cache, nil })
	// The first base is the process temp dir; a dead TMPDIR makes it fail.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "gone"))

	store, err := newSessionArtifactStore()
	if err != nil {
		t.Fatalf("store with a usable cache dir: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte("full output"))
	if err != nil || ref == "" {
		t.Fatalf("Put with fallback store = %q, %v", ref, err)
	}
}

// A working temp dir must not consult the cache dir at all: the cache
// filesystem may be slow or unavailable.
func TestSessionArtifactStoreDoesNotTouchTheCacheDirWhenTheTempDirWorks(t *testing.T) {
	consulted := false
	testswap.Swap(t, &sessionArtifactStoreCacheDir, func() (string, error) {
		consulted = true
		return "", errors.New("must not be consulted")
	})

	store, err := newSessionArtifactStore()
	if err != nil {
		t.Fatalf("store from a working temp dir: %v", err)
	}
	store.Close()
	if consulted {
		t.Fatal("the cache dir was resolved although the process temp dir served")
	}
}

// Every base failing is still an error, and it names both failures.
func TestSessionArtifactStoreReportsEveryBaseFailure(t *testing.T) {
	deadTemp := filepath.Join(t.TempDir(), "gone")
	deadCache := filepath.Join(t.TempDir(), "also-gone")
	t.Setenv("TMPDIR", deadTemp)
	testswap.Swap(t, &sessionArtifactStoreCacheDir, func() (string, error) { return deadCache, nil })

	store, err := newSessionArtifactStore()
	if err == nil || store != nil {
		t.Fatalf("store = %v, %v; want no store and an error", store, err)
	}
	for _, want := range []string{deadTemp, deadCache} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name the failed base %q", err, want)
		}
	}
}

// Full-output retention is best effort: Session already degrades when a Put
// fails, appending retention_failed to the tool result. Creating the store is
// the same kind of convenience, and must not turn a resumable session into a
// restore failure — a vanished temp dir is the live example.
func TestRestoreSurvivesArtifactStoreCreationFailure(t *testing.T) {
	installFailingArtifactStoreFactory(t, errors.New("temp dir is gone"))
	sess, err := RestoreSessionFromMetaWithConfig(
		newArtifactTestClient(),
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		artifactRestoreMeta(t),
		artifactRestoreConfig(t, t.TempDir()),
	)
	if err != nil {
		t.Fatalf("restore failed on artifact store creation: %v", err)
	}
	if sess.artifactStore != nil {
		t.Fatal("session kept an artifact store the factory did not return")
	}
	sess.Close()
}

// The notice must reach the client, and it must arrive after SESSION_START:
// a warning emitted during construction is lost for good. A fresh session
// proves the same degradation path the restore uses.
func TestArtifactStoreCreationFailureWarnsAfterSessionStart(t *testing.T) {
	installFailingArtifactStoreFactory(t, errors.New("temp dir is gone"))
	sess := newArtifactTestRoot(t)
	if sess.artifactStore != nil {
		t.Fatal("session kept an artifact store the factory did not return")
	}
	evs := transcriptWarningOrderingDrainAll(t, sess)

	sessionStartIdx, warningIdx := -1, -1
	for i, ev := range evs {
		switch ev.Kind {
		case events.EventSessionStart:
			if sessionStartIdx == -1 {
				sessionStartIdx = i
			}
		case events.EventWarning:
			if w, ok := ev.Data.(events.WarningData); ok &&
				w.Code == "artifact_store_unavailable" && warningIdx == -1 {
				warningIdx = i
			}
		}
	}
	if sessionStartIdx == -1 {
		t.Fatal("no SESSION_START on the stream")
	}
	if warningIdx == -1 {
		t.Fatal("no artifact_store_unavailable warning on the stream")
	}
	if warningIdx <= sessionStartIdx {
		t.Fatalf("warning (index %d) arrived before SESSION_START (index %d)", warningIdx, sessionStartIdx)
	}
}

// A delegate must share its tree's store, including when the tree has none: a
// delegate that minted its own would hand back artifact refs its root cannot
// read, and its close would delete them while the root is still live.
func TestDelegateInheritsADegradedRootsMissingStore(t *testing.T) {
	installFailingArtifactStoreFactory(t, errors.New("temp dir is gone"))
	root := newArtifactTestRoot(t)
	if root.artifactStore != nil {
		t.Fatal("root unexpectedly got a store")
	}
	// Storage recovers before the delegate starts; the delegate must still not
	// take ownership of a store of its own.
	installArtifactStoreFactory(t, func() (artifactStore, error) {
		return newFakeArtifactStore(), nil
	})

	child := spawnArtifactTestChild(t, root)
	if child.artifactStore != nil {
		t.Fatal("delegate minted its own store under a degraded root")
	}
	root.Close()
}

func TestRetainToolArtifactUsesRecoverableOutput(t *testing.T) {
	t.Parallel()
	store := newFakeArtifactStore()
	s := &Session{artifactStore: store}
	res := tool.ExecResult{
		Output:            "preview",
		FullOutput:        "event",
		RecoverableOutput: "model full",
		Truncated:         true,
	}

	ref := s.retainToolArtifact(&res)

	if ref != "artifact:abc" {
		t.Fatalf("ref = %q, want artifact:abc", ref)
	}
	if len(store.puts) != 1 || string(store.puts[0]) != "model full" {
		t.Fatalf("stored = %q, want exact recoverable output", store.puts)
	}
	if !strings.Contains(res.Output, "Full output: "+ref) {
		t.Fatalf("output = %q, want artifact handle footer", res.Output)
	}
	if !strings.Contains(res.Output, `read_transcript(transcript_ref="artifact:abc")`) {
		t.Fatalf("output = %q, want read_transcript instruction", res.Output)
	}
	if res.FullOutput != "event" {
		t.Fatalf("FullOutput = %q, want event text unchanged", res.FullOutput)
	}
}

func TestRetainToolArtifactWithNoStoreReportsFailure(t *testing.T) {
	t.Parallel()
	s := &Session{}
	res := tool.ExecResult{
		Output:            "preview",
		RecoverableOutput: "model full",
		Truncated:         true,
	}

	if ref := s.retainToolArtifact(&res); ref != "" {
		t.Fatalf("ref = %q, want no handle with no store", ref)
	}
	if !strings.Contains(res.Output, "retention_failed") {
		t.Fatalf("output = %q, want the reader told full output is missing", res.Output)
	}
}

func TestRetainToolArtifactFailureIsAvailabilityNeutralAndPreservesError(t *testing.T) {
	t.Parallel()
	store := newFakeArtifactStore()
	const sensitivePath = "/Users/operator/.evener/private/session-artifacts/model-output"
	store.putErr = &os.PathError{
		Op:   "write",
		Path: sensitivePath,
		Err:  errors.New("permission denied: storage detail secret=fixture"),
	}
	s := &Session{artifactStore: store}
	res := tool.ExecResult{
		Output:            "preview",
		FullOutput:        "event error",
		RecoverableOutput: "model error",
		Truncated:         true,
		IsError:           true,
	}

	ref := s.retainToolArtifact(&res)

	if ref != "" {
		t.Fatalf("ref = %q, want no handle after failed retention", ref)
	}
	if len(store.puts) != 1 {
		t.Fatalf("Put called %d times after retention failure, want exactly once", len(store.puts))
	}
	if !res.IsError {
		t.Fatal("retention failure cleared tool error state")
	}
	const wantOutput = "preview\n[retention_failed: full output could not be retained]"
	if res.Output != wantOutput {
		t.Fatalf("output = %q, want stable generic warning %q", res.Output, wantOutput)
	}
	for _, unavailableClaim := range []string{"artifact:", "event stream", "Full output:", "Read with:"} {
		if strings.Contains(res.Output, unavailableClaim) {
			t.Fatalf("output = %q, must not claim unavailable output via %q", res.Output, unavailableClaim)
		}
	}
	for _, sensitiveDetail := range []string{sensitivePath, "permission denied", "storage detail", "secret=fixture"} {
		if strings.Contains(res.Output, sensitiveDetail) {
			t.Fatalf("output = %q leaked sensitive retention detail %q", res.Output, sensitiveDetail)
		}
	}
	if res.FullOutput != "event error" {
		t.Fatalf("FullOutput = %q, want original error event text", res.FullOutput)
	}
}

func TestRetainToolArtifactLeavesUntruncatedResultAlone(t *testing.T) {
	t.Parallel()
	store := newFakeArtifactStore()
	s := &Session{artifactStore: store}
	res := tool.ExecResult{
		Output:            "complete",
		FullOutput:        "complete",
		RecoverableOutput: "complete",
	}

	if ref := s.retainToolArtifact(&res); ref != "" {
		t.Fatalf("ref = %q, want no handle for untruncated output", ref)
	}
	if len(store.puts) != 0 {
		t.Fatalf("Put called %d times for untruncated output", len(store.puts))
	}
	if res.Output != "complete" {
		t.Fatalf("Output = %q, want unchanged untruncated output", res.Output)
	}
}

func TestRetainToolArtifactExecToolPublishesSplitTextResultHandle(t *testing.T) {
	t.Parallel()
	modelOutput := strings.Repeat("model text ", 2_001)
	const eventOutput = "event-facing text remains complete and separate"
	store := newFakeArtifactStore()
	res, end := execArtifactTool(t, "retain_split", "call_split", func() (any, error) {
		return tool.TextResult{Output: modelOutput, FullOutput: eventOutput}, nil
	}, store)

	if len(store.puts) != 1 {
		t.Fatalf("Put called %d times, want once", len(store.puts))
	}
	if string(store.puts[0]) != modelOutput {
		t.Fatalf("stored split output length = %d, want exact %d-byte model output", len(store.puts[0]), len(modelOutput))
	}
	if res.FullOutput != eventOutput || end.Output != eventOutput {
		t.Fatalf("full outputs = result %q, event %q; want %q", res.FullOutput, end.Output, eventOutput)
	}
	if end.Error != "" {
		t.Fatalf("event Error = %q for successful split result", end.Error)
	}
	if end.OutputRef != "artifact:abc" {
		t.Fatalf("event OutputRef = %q, want artifact:abc", end.OutputRef)
	}
	if !strings.Contains(res.Output, "Full output: artifact:abc") {
		t.Fatalf("model Output = %q, want artifact footer", res.Output)
	}
}

func TestRetainToolArtifactExecToolPreservesErrorEvent(t *testing.T) {
	t.Parallel()
	errorOutput := "tool failed: " + strings.Repeat("error text ", 2_001)
	store := newFakeArtifactStore()
	res, end := execArtifactTool(t, "retain_error", "call_error", func() (any, error) {
		return nil, errors.New(errorOutput)
	}, store)

	if !res.IsError {
		t.Fatal("truncated error result lost IsError")
	}
	if len(store.puts) != 1 {
		t.Fatalf("Put called %d times, want once", len(store.puts))
	}
	if string(store.puts[0]) != errorOutput {
		t.Fatalf("stored error output length = %d, want exact %d bytes", len(store.puts[0]), len(errorOutput))
	}
	// The result keeps the whole error output; the end event carries a bounded
	// excerpt plus the true byte count, so an accumulated tail wins and a cold
	// slot still renders the head.
	if res.FullOutput != errorOutput {
		t.Fatalf("full error output changed: result length %d, want %d", len(res.FullOutput), len(errorOutput))
	}
	if got := len([]rune(end.Error)); got != events.ToolEndExcerptRunes {
		t.Fatalf("end event carried %d runes, want the %d-rune excerpt", got, events.ToolEndExcerptRunes)
	}
	if !strings.HasPrefix(errorOutput, end.Error) {
		t.Fatal("the excerpt is not the head of the error output")
	}
	if end.ErrorBytes != len(errorOutput) {
		t.Fatalf("ErrorBytes=%d, want the true %d-byte length", end.ErrorBytes, len(errorOutput))
	}
	if end.Output != "" {
		t.Fatalf("event Output = %q for error result", end.Output)
	}
	if end.OutputRef != "artifact:abc" {
		t.Fatalf("event OutputRef = %q, want artifact:abc", end.OutputRef)
	}
}

func TestRetainToolArtifactExecToolRetentionFailureOmitsOutputRef(t *testing.T) {
	t.Parallel()
	modelOutput := strings.Repeat("model text ", 2_001)
	const eventOutput = "event-facing text"
	store := newFakeArtifactStore()
	store.putErr = errors.New("retention unavailable")
	res, end := execArtifactTool(t, "retain_failure", "call_failure", func() (any, error) {
		return tool.TextResult{Output: modelOutput, FullOutput: eventOutput}, nil
	}, store)

	if len(store.puts) != 1 {
		t.Fatalf("Put called %d times after common-seam retention failure, want exactly once", len(store.puts))
	}
	if end.OutputRef != "" {
		t.Fatalf("event OutputRef = %q after failed retention", end.OutputRef)
	}
	if end.Output != eventOutput || end.Error != "" {
		t.Fatalf("event payload changed after retention failure: Output=%q Error=%q", end.Output, end.Error)
	}
	if !strings.Contains(res.Output, "retention_failed") || strings.Contains(res.Output, "artifact:") {
		t.Fatalf("model Output = %q, want availability-neutral retention warning", res.Output)
	}
}

func TestSessionArtifactStoreSharedByDescendantsOnly(t *testing.T) {
	t.Parallel()
	rootA := newArtifactTestRoot(t)
	rootB := newArtifactTestRoot(t)
	child := spawnArtifactTestChild(t, rootA)
	if rootA.artifactStore != child.artifactStore {
		t.Fatal("production child did not inherit store")
	}
	if rootA.artifactStore == rootB.artifactStore {
		t.Fatal("independent roots shared store")
	}
	if !rootA.ownsArtifactStore || child.ownsArtifactStore {
		t.Fatal("wrong ownership")
	}
}

func TestSessionArtifactStoreChildCloseDoesNotCloseStore(t *testing.T) {
	t.Parallel()
	root, store := newRecordingArtifactRoot(t)
	child := spawnArtifactTestChild(t, root)

	child.Close()
	if got := store.closeCount.Load(); got != 0 {
		t.Fatalf("child close closed store %d times", got)
	}
	root.Close()
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("root close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreRootCascadeClosesTrackedChildFirstAndExactlyOnce(t *testing.T) {
	t.Parallel()
	root, store := newRecordingArtifactRoot(t)
	child := spawnArtifactTestChild(t, root)
	store.onClose = func() {
		child.mu.Lock()
		defer child.mu.Unlock()
		if child.state != SessionClosed {
			t.Errorf("store closed before tracked child shutdown: state=%s", child.state)
		}
	}

	root.Close()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			root.Close()
		})
	}
	wg.Wait()
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("repeated/concurrent root close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreOwnedFreshConstructorFailureClosesStore(t *testing.T) {
	store := installRecordingArtifactStore(t)
	want := errors.New("new job manager fault")
	_, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sessionInitFault: func(point string) error {
				if point == "new_job_manager" {
					return want
				}
				return nil
			},
		},
	})
	if !errors.Is(err, want) {
		t.Fatalf("NewSession error = %v, want %v", err, want)
	}
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("fresh constructor failure close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreOwnedRestoredConstructorFailureClosesStore(t *testing.T) {
	store := installRecordingArtifactStore(t)
	want := errors.New("restored job manager fault")
	cfg := artifactRestoreConfig(t, t.TempDir())
	cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return want
		}
		return nil
	}
	_, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), artifactRestoreMeta(t), cfg)
	if !errors.Is(err, want) {
		t.Fatalf("RestoreSession error = %v, want %v", err, want)
	}
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("restored constructor failure close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreInheritedFreshConstructorFailurePreservesStore(t *testing.T) {
	t.Parallel()
	root, store := newRecordingArtifactRoot(t)
	want := errors.New("child job manager fault")
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "new_job_manager" {
			return want
		}
		return nil
	}

	if res := root.createDelegate(context.Background(), delegateArgs{Task: "child task"}); !errors.Is(res.Err, want) {
		t.Fatalf("production child constructor error = %v, want %v", res.Err, want)
	}
	if got := store.closeCount.Load(); got != 0 {
		t.Fatalf("inherited store closed by failed child constructor %d times", got)
	}
	root.Close()
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("root close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreDiscardOwnedRestoredCandidateClosesStore(t *testing.T) {
	store := installRecordingArtifactStore(t)
	candidate, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), artifactRestoreMeta(t), artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("restore candidate: %v", err)
	}
	candidate.ownsEnv = true
	candidate.discardRestoredCandidate()
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("discard owned candidate close count = %d, want 1", got)
	}
}
