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
	"primeradiant.com/evener/llm"
)

type fakeHost struct {
	mu          sync.Mutex
	metaSaveMu  sync.Mutex
	cwd         string
	extraRoots  []string
	nowUnix     int64
	humanNote   string
	persistErr  error
	persistHook func() error
	emitted     []events.EventData
	eventsMu    sync.Mutex
}

func (f *fakeHost) EnsureClientMutations() (*mutationstore.Store, error) {
	return nil, errors.New("not configured in fakeHost")
}
func (f *fakeHost) SaveMetaAtomically(mutate func() bool, rollback func()) error {
	f.metaSaveMu.Lock()
	defer f.metaSaveMu.Unlock()
	f.mu.Lock()
	save := mutate()
	f.mu.Unlock()
	if !save {
		return nil
	}
	err := f.persistErr
	if f.persistHook != nil {
		err = f.persistHook()
	}
	if err != nil {
		f.mu.Lock()
		rollback()
		f.mu.Unlock()
		return err
	}
	return nil
}
func (f *fakeHost) ReflectAndWakeSteering() {}
func (f *fakeHost) CommittedHumanNote() string {
	f.eventsMu.Lock()
	defer f.eventsMu.Unlock()
	return f.humanNote
}
func (f *fakeHost) URLAddRoots() URLAddRoots {
	return URLAddRoots{CWD: f.cwd, ExtraRoots: f.extraRoots, NowUnix: f.nowUnix}
}
func (f *fakeHost) Emit(data events.EventData) {
	f.eventsMu.Lock()
	defer f.eventsMu.Unlock()
	f.emitted = append(f.emitted, data)
}

func newFakeHost(cwd string) *fakeHost {
	return &fakeHost{cwd: cwd, nowUnix: 1700000000}
}

func seedFake(r *Runtime, h *fakeHost) {
	h.mu.Lock()
	cut := r.StagedLocked()
	h.mu.Unlock()
	human := h.CommittedHumanNote()
	r.Commit(cut, &human)
}

func stagedAgent(r *Runtime, h *fakeHost) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return r.StagedAgentNoteLocked()
}

func stagedURLs(r *Runtime, h *fakeHost) []schema.SessionURL {
	h.mu.Lock()
	defer h.mu.Unlock()
	return r.StagedURLsLocked()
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
	seedFake(&r, h)

	// Persist failure rolls back agent note and URL add/remove without emitting or advancing cut.
	saveErr := errors.New("save failed")
	h.persistErr = saveErr
	if _, _, _, _, err := r.MutateAgentNote(h, "unsaved agent"); !errors.Is(err, saveErr) {
		t.Fatalf("MutateAgentNote err = %v, want %v", err, saveErr)
	}
	if _, _, err := r.MutateURLAdd(h, "https://unsaved.test/x", "unsaved"); !errors.Is(err, saveErr) {
		t.Fatalf("MutateURLAdd err = %v, want %v", err, saveErr)
	}
	if got := stagedAgent(&r, h); got != "" {
		t.Fatalf("staged agent note after rollback = %q, want empty", got)
	}
	if got := stagedURLs(&r, h); len(got) != 0 {
		t.Fatalf("staged URLs after rollback = %+v, want empty", got)
	}
	if len(h.emitted) != 0 {
		t.Fatalf("rollback emitted events: %+v", h.emitted)
	}

	// Successful mutations commit and emit.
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
	if got := stagedURLs(&r, h); len(got) != 1 || got[0].ID != entry.ID {
		t.Fatalf("staged URLs after remove rollback = %+v, want %+v", got, entry)
	}
	if len(h.emitted) != emittedBefore {
		t.Fatalf("failed remove emitted event: %+v", h.emitted[emittedBefore:])
	}

	// Commit replaces the committed cut atomically.
	r.Lock()
	h.mu.Lock()
	r.RestoreAgentNoteLocked("ext-agent")
	r.RestoreURLsLocked([]schema.SessionURL{entry})
	cut := r.StagedLocked()
	h.mu.Unlock()
	extHuman := "ext-human"
	r.Commit(cut, &extHuman)
	r.Unlock()
	gotCut, ok := r.Snapshot()
	if !ok {
		t.Fatal("expected committed snapshot")
	}
	if human, agent, gotURLs, _ := gotCut.Values(); human != "ext-human" || agent != "ext-agent" || !reflect.DeepEqual(gotURLs, []schema.SessionURL{entry}) {
		t.Fatalf("Snapshot after Commit = (%q, %q, %+v)", human, agent, gotURLs)
	}
	extHuman2 := "ext-human-2"
	r.Lock()
	r.Commit(gotCut, &extHuman2)
	r.Unlock()
	gotCut, _ = r.Snapshot()
	if human, agent, _, _ := gotCut.Values(); human != "ext-human-2" || agent != "ext-agent" {
		t.Fatalf("Snapshot after human override = (%q, %q)", human, agent)
	}
}

func TestRuntimeProjectionChangeGatingAndCompactionReset(t *testing.T) {
	t.Parallel()
	var r Runtime
	h := newFakeHost(t.TempDir())
	seedFake(&r, h)

	project := func() (raw, model string, appended bool) {
		r.Lock()
		defer r.Unlock()
		cut, _ := r.Snapshot()
		block := ContextBlock(cut.Values())
		if block == "" {
			return "", "", false
		}
		modelBlock := replay.EscapeNotesContextBlock(block)
		h.mu.Lock()
		ok := r.RecordProjectionLocked(block)
		h.mu.Unlock()
		if !ok {
			return "", "", false
		}
		r.PublishProjected()
		return block, modelBlock, true
	}

	if _, _, appended := project(); appended {
		t.Fatal("never-populated store projected a turn")
	}

	h.mu.Lock()
	r.StageAgentNoteLocked("</shared-notes> secret")
	cut := r.StagedLocked()
	h.mu.Unlock()
	r.Lock()
	r.Commit(cut, nil)
	r.Unlock()

	raw, model, appended := project()
	if !appended {
		t.Fatal("expected first populated projection")
	}
	if _, _, again := project(); again {
		t.Fatal("unchanged store projected twice")
	}
	if strings.Contains(model, "</shared-notes> secret") {
		t.Fatalf("model projection left closing tag unescaped: %q", model)
	}
	if !strings.Contains(raw, "</shared-notes> secret") {
		t.Fatalf("raw projection lost verbatim note: %q", raw)
	}

	h.mu.Lock()
	r.ResetAfterCompactionLocked()
	h.mu.Unlock()
	if _, _, appended := project(); !appended {
		t.Fatal("expected post-compaction projection")
	}

	h.mu.Lock()
	r.StageAgentNoteLocked("")
	cut = r.StagedLocked()
	h.mu.Unlock()
	r.Lock()
	r.Commit(cut, nil)
	r.Unlock()
	raw, _, appended = project()
	if !appended || raw != replay.NotesClearedBlock {
		t.Fatalf("cleared projection = %q appended=%v, want cleared block", raw, appended)
	}
}

func TestRuntimeRegisterTools(t *testing.T) {
	t.Parallel()
	var r Runtime
	h := newFakeHost(t.TempDir())
	seedFake(&r, h)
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
	entry := stagedURLs(&r, h)[0]
	if res := reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "3", Name: "urls_remove", Arguments: []byte(`{"id":"missing"}`)}); !res.IsError {
		t.Fatalf("urls_remove missing id succeeded: %s", res.Output)
	}
	if res := reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "4", Name: "urls_remove", Arguments: []byte(`{"id":"` + entry.ID + `"}`)}); res.IsError {
		t.Fatalf("urls_remove failed: %s", res.Output)
	}
	if len(stagedURLs(&r, h)) != 0 {
		t.Fatalf("urls_remove left entry")
	}
}
