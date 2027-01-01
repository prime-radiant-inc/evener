package agent

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

var nativeMemoryToolNames = []string{"memory_read", "memory_write", "memory_edit", "memory_search", "memory_delete"}

// memorySaveToolNames are the native memory tools that change pages; a
// delegate gets only memoryReadToolNames.
var (
	memorySaveToolNames = []string{"memory_write", "memory_edit", "memory_delete"}
	memoryReadToolNames = []string{"memory_read", "memory_search"}
)

// memoryScopes lists every memory scope in projection order.
var memoryScopes = memoryview.Scopes

// ErrMemoryIndexGenerated refuses a write, edit or delete of the generated
// index; the index is rendered from the scope's pages, never stored.
var ErrMemoryIndexGenerated = memoryview.ErrIndexGenerated

// ErrMemoryPathControlCharacter refuses a write or edit of a path holding a
// control character (execenv.PathHasControl), which no index line can link to.
var ErrMemoryPathControlCharacter = memoryview.ErrPathControlCharacter

type memoryContextSection = memoryview.ContextSection

// MemoryScopeBinding resolves scope to its directory under the memory state
// root: personal memory is the root's memory directory, and project memory is
// the memory directory in that project's own state directory,
// projects/<Project.ID>. An error means the scope is unknown or not bound for
// the acting session.
func MemoryScopeBinding(projectID, scope string) (string, error) {
	return memoryview.ScopeBinding(projectID, scope)
}

// MemoryLocalPath validates that page is relative to its scope root and never
// escapes it.
func MemoryLocalPath(page string) (string, error) { return memoryview.LocalPath(page) }

// StampMemoryPage returns raw with updated and by stamps set when rel is a
// Markdown page, plus the notes the tool result should end with.
func StampMemoryPage(rel string, raw []byte, now time.Time, by string) (stamped []byte, notes string) {
	return memoryview.StampPage(rel, raw, now, by)
}

// MemoryReadIsMedia reports whether the native image or document parsers
// recognize a read's content at path as media.
func MemoryReadIsMedia(path, content string) bool { return memoryview.ReadIsMedia(path, content) }

// MemoryIndexSliceFooter returns the continuation footer for a sliced
// MEMORY.md index read when the rendered window ends before the last line.
func MemoryIndexSliceFooter(body, rendered, scope, toolName string) string {
	return memoryview.IndexSliceFooter(body, rendered, scope, toolName)
}

// MemorySearch runs the shared memory_search semantics over env's scope.
func MemorySearch(ctx context.Context, env *execenv.LocalExecutionEnvironment, pagePath string, args map[string]any) (string, error) {
	return memoryview.Search(ctx, env, pagePath, args)
}

// DecodeMemoryEdits decodes a memory_edit call's edits array into file edits.
func DecodeMemoryEdits(args map[string]any) ([]execenv.FileEdit, error) {
	return memoryview.DecodeEdits(args)
}

// PruneEmptyMemoryDirectories removes empty directories above file up to, but
// never including, env's scope root.
func PruneEmptyMemoryDirectories(env *execenv.LocalExecutionEnvironment, file string) {
	memoryview.PruneEmptyDirectories(env, file)
}

func memoryPageSizeNote(size int, withSkill bool) string {
	return memoryview.PageSizeNote(size, withSkill)
}

// sessionMemoryHost adapts Session to memoryview.Host without exposing Session
// internals to memoryview.
type sessionMemoryHost struct{ s *Session }

func (h sessionMemoryHost) Disabled() bool                   { return memoryNamespaceUnavailable(&h.s.cfg) }
func (h sessionMemoryHost) StateRoot() string                { return h.s.cfg.MemoryStateRoot }
func (h sessionMemoryHost) ProjectID() string                { return h.s.cfg.MemoryProjectID }
func (h sessionMemoryHost) SessionID() string                { return h.s.ID() }
func (h sessionMemoryHost) ContextEnabled() bool             { return h.s.memoryContextEnabled() }
func (h sessionMemoryHost) SaveInstructionsEnabled() bool    { return h.s.memorySaveInstructionsEnabled() }
func (h sessionMemoryHost) GardeningSkillAvailable() bool    { return h.s.memoryGardeningSkillAvailable() }
func (h sessionMemoryHost) ProviderToolName(n string) string { return h.s.providerVisibleToolName(n) }
func (h sessionMemoryHost) Now() time.Time                   { return h.s.sclock().Now() }
func (h sessionMemoryHost) NewTimer(d time.Duration) clock.Timer {
	return h.s.sclock().NewTimer(d)
}
func (h sessionMemoryHost) RealBudget() bool { return h.s.cfg.testOnly.memoryRealBudget }
func (h sessionMemoryHost) FileToolTracker(env *execenv.LocalExecutionEnvironment) filetool.Tracker {
	return h.s.fileToolTracker(env)
}
func (h sessionMemoryHost) IsClosing() bool {
	h.s.mu.Lock()
	closing := h.s.closing
	h.s.mu.Unlock()
	return closing
}
func (h sessionMemoryHost) SessionDone() <-chan struct{} {
	if h.s.sessionCtx == nil {
		return nil
	}
	return h.s.sessionCtx.Done()
}
func (h sessionMemoryHost) AppendMemoryContext(msg llm.Message) {
	h.s.appendTurnWithTranscriptMessage(schema.TurnMemoryContext, msg, msg)
}
func (h sessionMemoryHost) BeforeIO(scope, operation string) error {
	if fn := h.s.cfg.testOnly.memoryBeforeIO; fn != nil {
		return fn(scope, operation)
	}
	return nil
}

func (s *Session) memoryHost() memoryview.Host { return sessionMemoryHost{s} }

func (s *Session) memoryScopeBinding(scope string) (string, error) {
	return MemoryScopeBinding(s.cfg.MemoryProjectID, scope)
}

// homeMemoryProjectID binds a session saved before project memory the way
// launch binds a new one, resolving its own home directory rather than
// wherever the resume was invoked. A home that is relative or no longer
// resolves leaves the session unbound.
func homeMemoryProjectID(env execenv.ExecutionEnvironment, meta schema.SessionMeta) string {
	home := meta.HomeDir()
	if !filepath.IsAbs(home) {
		return ""
	}
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok {
		rooted := local.WithWorkingDirectory(home)
		defer func() { _ = rooted.DisposeSessionScratch() }()
		if rooted.SandboxReRootError() != nil {
			return ""
		}
		env = rooted
	}
	project, err := identifier.ResolveProjectWith(home, execenv.NewProjectResolver(env))
	if err != nil {
		return ""
	}
	return project.ID
}

func (s *Session) memoryContextEnabled() bool {
	return !s.cfg.DisableMemory && s.cfg.MemoryStateRoot != "" && s.reg != nil && s.reg.Get("memory_read") != nil
}

// gardeningMemorySkillName is the bundled skill whose instructions correct
// memory pages with memory_write, memory_edit and memory_delete.
const gardeningMemorySkillName = skill.GardeningMemorySkillName

// skillAvailableToSession reports whether this session may advertise and load a
// catalog skill.
func (s *Session) skillAvailableToSession(name string) bool {
	if d, ok := s.skills.Entries[name]; ok {
		return s.skillAvailability().DescriptorAvailable(d)
	}
	return s.skillAvailability().SkillAvailable(name)
}

func (s *Session) skillAvailability() skill.SessionAvailability {
	return skill.SessionAvailability{
		MemorySaveAvailable:  s.memorySaveInstructionsEnabled(),
		RunningJobsAvailable: s.canInstructTool("delegate") || s.canInstructTool("job_watch") || s.canInstructTool("job_list"),
		WorktreeAvailable:    s.canInstructTool("manage_worktree") && !s.worktreeDisposeOnlySurface(),
		DisplayHTMLAvailable: s.canInstructTool("display_html"),
		TranscriptsAvailable: s.canInstructTool("read_transcript") || s.canInstructTool("find_session_transcripts"),
		CodeModeAvailable:    s.canInstructTool("run_code"),
	}
}

func (s *Session) memorySaveInstructionsEnabled() bool {
	if !s.memoryContextEnabled() {
		return false
	}
	for _, name := range memorySaveToolNames {
		if !s.canInstructTool(name) {
			return false
		}
	}
	return true
}

func (s *Session) memoryGardeningSkillAvailable() bool {
	if !s.skillAvailableToSession(gardeningMemorySkillName) || !s.canInstructTool("use_skill") {
		return false
	}
	for _, descriptor := range s.skills.ModelEntries() {
		if descriptor.CatalogName == gardeningMemorySkillName {
			return true
		}
	}
	return false
}

func (s *Session) unavailableMemoryToolNames() []string {
	var denied []string
	for _, name := range nativeMemoryToolNames {
		if s.reg == nil || s.reg.Get(name) == nil {
			denied = append(denied, name)
		}
	}
	return denied
}

// filterUnavailableMemoryTools strips memory tools when disabled/unbound and
// strips save tools from delegates. Run after registration, before caching definitions.
func (s *Session) filterUnavailableMemoryTools() {
	if memoryNamespaceUnavailable(&s.cfg) {
		for name := range s.reg.RegisteredNames() {
			if strings.HasPrefix(name, "memory_") {
				s.reg.Remove(name)
			}
		}
		return
	}
	if s.isSubagentSession() {
		for _, name := range memorySaveToolNames {
			s.reg.Remove(name)
		}
	}
}

// memoryNamespaceUnavailable reports that cfg has no memory namespace, so
// filterUnavailableMemoryTools removes every memory_-prefixed tool name.
func memoryNamespaceUnavailable(cfg *SessionConfig) bool {
	return cfg.DisableMemory || cfg.MemoryStateRoot == ""
}

func registerMemoryTools(reg *tool.Registry, s *Session) error {
	return memoryview.RegisterTools(reg, &s.memory, s.memoryHost())
}

func (s *Session) openMemoryEnvironment(scope string) (*execenv.LocalExecutionEnvironment, error) {
	return s.memory.OpenEnvironment(s.memoryHost(), scope)
}

func (s *Session) closeMemoryEnvironments() {
	s.memory.Close()
}

func (s *Session) appendMemoryContext(sections []memoryContextSection) {
	s.memory.AppendContext(s.memoryHost(), sections)
}

func (s *Session) resetMemoryProjectionAfterCompaction() {
	s.memory.ResetAfterCompaction()
}

// restoreMemoryProjection seeds which scopes were observed in restored or
// forked history.
func (s *Session) restoreMemoryProjection(history []schema.Turn) {
	if memoryNamespaceUnavailable(&s.cfg) {
		return
	}
	var observed []string
	for _, turn := range history {
		if len(observed) == len(memoryScopes) {
			break
		}
		if turn.Kind != schema.TurnMemoryContext {
			continue
		}
		sections, _ := apptranscript.ParseMemoryContext(turn.Message.Text())
		for _, section := range sections {
			if section.Index != nil && slices.Contains(memoryScopes, section.Scope) && !slices.Contains(observed, section.Scope) {
				observed = append(observed, section.Scope)
			}
		}
	}
	s.memory.RestoreProjection(s.memoryHost(), observed)
}

func (s *Session) maybeAppendMemoryContext(ctx context.Context, turnStart bool) {
	s.memory.MaybeAppendContext(ctx, s.memoryHost(), turnStart)
}
