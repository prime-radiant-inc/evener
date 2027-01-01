package notes

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

type fakeHost struct {
	mu            sync.Mutex
	metaSaveMu    sync.Mutex
	sessionID     string
	cwd           string
	extraRoots    []string
	nowUnix       int64
	humanNote     string
	persistErr    error
	persistHook   func() error
	emitted       []events.EventData
	appendedModel []llm.Message
	appendedRaw   []llm.Message
	eventsMu      sync.Mutex
}

func (f *fakeHost) Lock()           { f.mu.Lock() }
func (f *fakeHost) Unlock()         { f.mu.Unlock() }
func (f *fakeHost) LockMetaSave()   { f.metaSaveMu.Lock() }
func (f *fakeHost) UnlockMetaSave() { f.metaSaveMu.Unlock() }
func (f *fakeHost) SessionID() string {
	return f.sessionID
}
func (f *fakeHost) EnsureClientMutations() (*mutationstore.Store, error) {
	return nil, errors.New("not configured in fakeHost")
}
func (f *fakeHost) CommittedHumanNote() string {
	f.eventsMu.Lock()
	defer f.eventsMu.Unlock()
	return f.humanNote
}
func (f *fakeHost) NormalizeMutationError(_ string, err error) error { return err }
func (f *fakeHost) ApplyHumanNoteCommit(*mutationstore.Snapshot, *mutationstore.Record, string, bool) appwire.MutationProjectionState {
	return appwire.MutationProjectionRemoved
}
func (f *fakeHost) ReflectAndWakeSteering() {}
func (f *fakeHost) PersistMeta() error {
	return f.PersistMetaLocked()
}
func (f *fakeHost) PersistMetaLocked() error {
	if f.persistHook != nil {
		return f.persistHook()
	}
	return f.persistErr
}
func (f *fakeHost) URLAddRootsLocked() (string, []string, int64) {
	return f.cwd, f.extraRoots, f.nowUnix
}
func (f *fakeHost) Emit(data events.EventData) {
	f.eventsMu.Lock()
	defer f.eventsMu.Unlock()
	f.emitted = append(f.emitted, data)
}
func (f *fakeHost) AppendNotesContextTurn(modelBody, rawBody llm.Message) {
	f.eventsMu.Lock()
	defer f.eventsMu.Unlock()
	f.appendedModel = append(f.appendedModel, modelBody)
	f.appendedRaw = append(f.appendedRaw, rawBody)
}

func newFakeHost(cwd string) *fakeHost {
	return &fakeHost{sessionID: "sess-1", cwd: cwd, nowUnix: 1700000000}
}

func testFileURL(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

// The availability check applies the session environment's own permission
// boundary: masked and out-of-policy targets are unreachable without revealing
// whether they exist, while remote links are never treated as local targets.
func TestUrlsAddTargetAccessibleUsesSessionPermissions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(root)
	t.Cleanup(env.Cleanup)
	maskedDir := filepath.Join(root, "private")
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:        sandbox.ModeRestricted,
		FileTool:    sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{root}},
		MaskedPaths: []string{maskedDir},
	}
	public := filepath.Join(root, "public.md")
	if err := os.WriteFile(public, []byte("public"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !URLsAddTargetAccessible(env, testFileURL(public)) {
		t.Fatal("in-root accessible file reported unreachable")
	}
	if err := os.MkdirAll(maskedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	masked := filepath.Join(maskedDir, "secret.md")
	if err := os.WriteFile(masked, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if URLsAddTargetAccessible(env, testFileURL(masked)) {
		t.Fatal("masked existing file reported reachable")
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if URLsAddTargetAccessible(env, testFileURL(outside)) {
		t.Fatal("out-of-policy existing file reported reachable")
	}
	if !URLsAddTargetAccessible(env, "https://example.invalid/path") {
		t.Fatal("remote link treated as an unreachable local target")
	}
}

func TestRuntimeMutateRollbackAndExternalSync(t *testing.T) {
	t.Parallel()
	var r Runtime
	h := newFakeHost(t.TempDir())
	h.humanNote = "seed-human"
	r.SeedCommitted(h)

	// Persist failure rolls back agent note and URL add/remove without emitting or advancing cut.
	saveErr := errors.New("save failed")
	h.persistErr = saveErr
	if _, _, _, _, err := r.MutateAgentNote(h, "unsaved agent"); !errors.Is(err, saveErr) {
		t.Fatalf("MutateAgentNote err = %v, want %v", err, saveErr)
	}
	if _, _, err := r.MutateURLAdd(h, "https://unsaved.test/x", "unsaved"); !errors.Is(err, saveErr) {
		t.Fatalf("MutateURLAdd err = %v, want %v", err, saveErr)
	}
	if got := r.StagedAgentNote(h); got != "" {
		t.Fatalf("staged agent note after rollback = %q, want empty", got)
	}
	if got := r.StagedURLs(h); len(got) != 0 {
		t.Fatalf("staged URLs after rollback = %+v, want empty", got)
	}
	if len(h.emitted) != 0 {
		t.Fatalf("rollback emitted events: %+v", h.emitted)
	}

	// Successful mutations commit, emit, and project once until changed or reset.
	h.persistErr = nil
	if _, changed, _, _, err := r.MutateAgentNote(h, "saved agent"); err != nil || !changed {
		t.Fatalf("MutateAgentNote = changed:%v err:%v", changed, err)
	}
	entry, urls, err := r.MutateURLAdd(h, "https://saved.test/a", "doc")
	if err != nil || len(urls) != 1 {
		t.Fatalf("MutateURLAdd = %+v, %v", urls, err)
	}
	// Remove failure rolls back and emits nothing.
	h.persistErr = saveErr
	emittedBefore := len(h.emitted)
	if _, _, err := r.MutateURLRemove(h, entry.ID); !errors.Is(err, saveErr) {
		t.Fatalf("MutateURLRemove err = %v, want %v", err, saveErr)
	}
	if got := r.StagedURLs(h); len(got) != 1 || got[0].ID != entry.ID {
		t.Fatalf("staged URLs after remove rollback = %+v, want %+v", got, entry)
	}
	if len(h.emitted) != emittedBefore {
		t.Fatalf("failed remove emitted event: %+v", h.emitted[emittedBefore:])
	}
	h.persistErr = nil

	// SyncExternal replaces the committed cut atomically; RunExternalURLRemove
	// leaves staged/committed untouched when persist returns false or error.
	r.SyncExternal(h, "ext-human", "ext-agent", []schema.SessionURL{entry})
	if human, agent, gotURLs := r.SnapshotAll(h); human != "ext-human" || agent != "ext-agent" || !reflect.DeepEqual(gotURLs, []schema.SessionURL{entry}) {
		t.Fatalf("SnapshotAll after SyncExternal = (%q, %q, %+v)", human, agent, gotURLs)
	}
	r.SyncExternalHumanNote(h, "ext-human-2")
	if human, agent, _ := r.SnapshotAll(h); human != "ext-human-2" || agent != "ext-agent" {
		t.Fatalf("SnapshotAll after SyncExternalHumanNote = (%q, %q)", human, agent)
	}
	if removed, err := r.RunExternalURLRemove(h, entry.ID, func() (bool, error) { return false, nil }); err != nil || removed {
		t.Fatalf("RunExternalURLRemove noop = %v, %v", removed, err)
	}
	if len(r.StagedURLs(h)) != 1 {
		t.Fatalf("noop RunExternalURLRemove removed entry")
	}
	if removed, err := r.RunExternalURLRemove(h, entry.ID, func() (bool, error) { return true, nil }); err != nil || !removed {
		t.Fatalf("RunExternalURLRemove = %v, %v", removed, err)
	}
	if _, _, gotURLs := r.SnapshotAll(h); len(gotURLs) != 0 {
		t.Fatalf("RunExternalURLRemove left URLs: %+v", gotURLs)
	}
}

func TestRuntimeProjectionChangeGatingAndCompactionReset(t *testing.T) {
	t.Parallel()
	var r Runtime
	h := newFakeHost(t.TempDir())
	r.SeedCommitted(h)

	r.MaybeAppendContext(h)
	if len(h.appendedRaw) != 0 {
		t.Fatalf("never-populated store projected %d turns", len(h.appendedRaw))
	}

	r.SetAgentNote(h, "</shared-notes> secret")
	r.MaybeAppendContext(h)
	r.MaybeAppendContext(h)
	if len(h.appendedRaw) != 1 {
		t.Fatalf("unchanged store projected %d turns, want 1", len(h.appendedRaw))
	}
	if strings.Contains(h.appendedModel[0].Text(), "</shared-notes> secret") {
		t.Fatalf("model projection left closing tag unescaped: %q", h.appendedModel[0].Text())
	}
	if !strings.Contains(h.appendedRaw[0].Text(), "</shared-notes> secret") {
		t.Fatalf("raw projection lost verbatim note: %q", h.appendedRaw[0].Text())
	}

	r.ResetAfterCompaction(h)
	r.MaybeAppendContext(h)
	if len(h.appendedRaw) != 2 {
		t.Fatalf("post-compaction projection count = %d, want 2", len(h.appendedRaw))
	}

	r.SetAgentNote(h, "")
	r.MaybeAppendContext(h)
	if len(h.appendedRaw) != 3 || h.appendedRaw[2].Text() != replay.NotesClearedBlock {
		t.Fatalf("cleared projection = %q (count %d), want cleared block", h.appendedRaw[len(h.appendedRaw)-1].Text(), len(h.appendedRaw))
	}
}

func TestRuntimeRegisterTools(t *testing.T) {
	t.Parallel()
	var r Runtime
	h := newFakeHost(t.TempDir())
	r.SeedCommitted(h)
	reg := tool.NewRegistry()
	register := func(reg *tool.Registry, rt tool.RegisteredTool) error { return reg.Register(rt) }
	if err := r.RegisterTools(reg, register, h); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}
	if reg.Get("notes_human_set") != nil {
		t.Fatal("notes_human_set must not be registered as an agent tool")
	}
	for _, name := range []string{"notes_agent_set", "urls_add", "urls_remove", "notes_read"} {
		if reg.Get(name) == nil {
			t.Fatalf("missing tool %q", name)
		}
	}
	env := execenv.NewLocalExecutionEnvironment(h.cwd)
	t.Cleanup(env.Cleanup)
	ctx := context.Background()
	if res := reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "1", Name: "notes_agent_set", Arguments: []byte(`{"content":"hi"}`)}); res.IsError {
		t.Fatalf("notes_agent_set failed: %s", res.Output)
	}
	if res := reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "2", Name: "urls_add", Arguments: []byte(`{"url":"https://x.test/a","label":"doc"}`)}); res.IsError {
		t.Fatalf("urls_add failed: %s", res.Output)
	}
	entry := r.StagedURLs(h)[0]
	if res := reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "3", Name: "urls_remove", Arguments: []byte(`{"id":"missing"}`)}); !res.IsError {
		t.Fatalf("urls_remove missing id succeeded: %s", res.Output)
	}
	if res := reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "4", Name: "urls_remove", Arguments: []byte(`{"id":"` + entry.ID + `"}`)}); res.IsError {
		t.Fatalf("urls_remove failed: %s", res.Output)
	}
	if len(r.StagedURLs(h)) != 0 {
		t.Fatalf("urls_remove left entry")
	}
}
